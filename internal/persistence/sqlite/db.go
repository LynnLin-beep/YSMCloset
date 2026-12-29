// Package sqlite 是 app.Store / app.Tx 的 SQLite 适配器：迁移、仓储与可见性 SQL。
//
// 约束（设计稿 §2、§4.1、§4.2、§10；计划 T3）：
//   - 纯 Go 驱动 modernc.org/sqlite，CGO_ENABLED=0；固定 WAL + busy_timeout + foreign_keys。
//   - 单写连接池（SetMaxOpenConns(1)）：读也走同一连接，读判定与写入共享同一代次快照。
//   - 可见性谓词只在 visibility.go 组装，上层不得自拼（app.ModelRepo 注释同义）。
//   - 时间戳一律 UTC 微秒整数；排序固定 updated_at DESC, model_id ASC。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"

	_ "modernc.org/sqlite" // 注册 "sqlite" 驱动
)

// dsnPragmas 是计划 T3 要求 1 的固定连接串参数。
const dsnPragmas = "_pragma=journal_mode(WAL)" +
	"&_pragma=busy_timeout(5000)" +
	"&_pragma=foreign_keys(1)" +
	"&_pragma=synchronous(NORMAL)"

// openTimeout 是 Open 内建库与迁移的上限。
const openTimeout = 30 * time.Second

// DB 实现 app.Store。*DB 可直接传给 internal/app 组合根。
type DB struct {
	sql *sql.DB
	// noGroupHead 是物化组头读路径的**反向**开关（零值 = 用物化，见 db_grouphead.go）。
	noGroupHead bool
	// groupHeadRatio 是"需要补正的组占总组数"的比例阈值（百分比；0 ⇒ 默认 50，见 db_grouphead.go）。
	groupHeadRatio int
	// headFallback 统计"回退集太大、整条请求退回现算"的次数（见 grouphead.go）。
	headFallback atomic.Int64
}

var _ app.Store = (*DB)(nil)

// Open 打开（必要时创建）数据库文件、应用挂起的迁移，返回可用的 *DB。
//
// path 可以是普通文件路径，也可以是 "file:" 开头的 SQLite URI。
func Open(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("sqlite: empty database path")
	}
	// 相对路径在 SQLite URI 里会被当成 authority（"invalid uri authority"），
	// 先转成绝对路径，避免"能否打开取决于启动目录"的隐患。
	if !strings.HasPrefix(path, "file:") && !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("sqlite: resolve %q: %w", path, err)
		}
		path = abs
	}
	pool, err := sql.Open("sqlite", buildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %q: %w", path, err)
	}
	// SQLite 单写；连接池收缩到 1 保证同一时刻只有一个事务持有库，
	// 避免 "database is locked" 与判定/写入跨连接不一致（设计稿 §10）。
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("sqlite: ping %q: %w", path, err)
	}
	if err := applyMigrations(ctx, pool, time.Now().UTC()); err != nil {
		_ = pool.Close()
		return nil, err
	}
	return &DB{sql: pool}, nil
}

// buildDSN 组装带固定 pragma 的连接串。
func buildDSN(path string) string {
	if strings.HasPrefix(path, "file:") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + dsnPragmas
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: dsnPragmas}
	return u.String()
}

// Close 释放底层连接池。
func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	return db.sql.Close()
}

// Ping 检查数据库可达（启动自检与 readiness 探针使用）。
func (db *DB) Ping(ctx context.Context) error {
	if db == nil || db.sql == nil {
		return fmt.Errorf("sqlite: not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return db.sql.PingContext(ctx)
}

type txCtxKey struct{}

// WithTx 在单个事务中执行 fn；fn 返回错误则回滚。
//
// 事务内必须只通过传入的 Tx 访问数据：连接池只有 1 个连接，
// 在事务未结束时旁路使用 db.sql 会自锁。为尽早暴露该错误，
// 嵌套调用 WithTx 会直接返回错误而不是死锁。
//
// 这里**不做**死锁重试，与 MariaDB 版不同（MariaDB 的 WithTx 会在事务边界重跑
// 整个 fn）。为什么策略不同：
//   - SQLite 是单写者（SetMaxOpenConns(1)），不存在两个写事务互相持锁等对方，
//     因此没有 InnoDB 那种「死锁是预期行为」的场景；
//   - 写锁竞争的表现是 SQLITE_BUSY，已由连接串里的 busy_timeout(5000) 在驱动层
//     等待解决，应用层再重试只会把一个已经不存在的失败模式当成常态；
//   - 事务内重试单条语句在这里同样无意义（回滚是事务级的），而整事务重跑没有
//     需要救的错误，只会平白引入「回调必须可安全重跑」的契约负担。
func (db *DB) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(txCtxKey{}) != nil {
		return fmt.Errorf("sqlite: WithTx must not be nested")
	}
	sqlTx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin: %w", err)
	}
	t := &tx{q: sqlTx, sqlTx: sqlTx, noGroupHead: db.noGroupHead, groupHeadRatio: db.groupHeadRatio,
		headFallback: &db.headFallback}

	// 只要没提交就回滚，无论以何种方式离开（返回、错误、panic、runtime.Goexit）。
	// 旧写法只在 panic 分支回滚，t.Fatalf（Goexit）会让事务一直开着并占住连接。
	committed := false
	defer func() {
		if !committed {
			_ = sqlTx.Rollback()
		}
	}()

	if err := fn(context.WithValue(ctx, txCtxKey{}, t), t); err != nil {
		return err
	}
	if err := sqlTx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit: %w", err)
	}
	committed = true
	return nil
}

// Stats 暴露连接池统计，供测试与启动自检确认单写约束。
func (db *DB) Stats() sql.DBStats { return db.sql.Stats() }

// querier 是 *sql.Tx 的最小子集，仓储只依赖它，保证始终在事务内执行。
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// tx 实现 app.Tx：同一事务内共享 *sql.Tx，保证读判定与写入同快照。
type tx struct {
	q     querier
	sqlTx *sql.Tx

	// noGroupHead 让事务内的 modelRepo 继承 DB 的物化组头开关（见 db_grouphead.go）。
	noGroupHead bool
	// groupHeadRatio 同理：继承 DB 上的比例阈值配置。
	groupHeadRatio int
	// headFallback 同理：指向 DB 上的计数器（指针共享，不是拷贝）。
	headFallback *atomic.Int64

	identities *identityRepo
	sessions   *sessionRepo
	models     *modelRepo
	groups     *groupRepo
	revisions  *revisionRepo
	tags       *tagRepo
	policies   *policyRepo
	roots      *rootRepo
	sources    *sourceRepo
	jobs       *jobRepo
	artifacts  *artifactRepo
	audit      *auditRepo
	settings   *settingsRepo
}

var _ app.Tx = (*tx)(nil)

func (t *tx) Identities() app.IdentityRepo {
	if t.identities == nil {
		t.identities = &identityRepo{q: t.q}
	}
	return t.identities
}

func (t *tx) Sessions() app.SessionRepo {
	if t.sessions == nil {
		t.sessions = &sessionRepo{q: t.q}
	}
	return t.sessions
}

func (t *tx) Models() app.ModelRepo {
	if t.models == nil {
		t.models = &modelRepo{q: t.q, noGroupHead: t.noGroupHead, groupHeadRatio: t.groupHeadRatio,
			headFallback: t.headFallback}
	}
	return t.models
}

// Groups 是模型组仓储（同模型多版本，ADR 0003）。
//
// 与 *DB.Groups() 是同一个端口的两个访问点：事务内（ingest 写归属时）走这里，
// 与目录写入共享同一快照；独立于目录事务的管理操作由组合根注入。
func (t *tx) Groups() app.GroupRepo {
	if t.groups == nil {
		t.groups = &groupRepo{q: t.q}
	}
	return t.groups
}

func (t *tx) Revisions() app.RevisionRepo {
	if t.revisions == nil {
		t.revisions = &revisionRepo{q: t.q}
	}
	return t.revisions
}

func (t *tx) Tags() app.TagRepo {
	if t.tags == nil {
		t.tags = &tagRepo{q: t.q}
	}
	return t.tags
}

func (t *tx) Policies() app.PolicyRepo {
	if t.policies == nil {
		t.policies = &policyRepo{q: t.q}
	}
	return t.policies
}

func (t *tx) Roots() app.RootRepo {
	if t.roots == nil {
		t.roots = &rootRepo{q: t.q}
	}
	return t.roots
}

func (t *tx) Sources() app.SourceRepo {
	if t.sources == nil {
		t.sources = &sourceRepo{q: t.q}
	}
	return t.sources
}

func (t *tx) Jobs() app.JobRepo {
	if t.jobs == nil {
		t.jobs = &jobRepo{q: t.q}
	}
	return t.jobs
}

func (t *tx) Artifacts() app.ArtifactRepo {
	if t.artifacts == nil {
		t.artifacts = &artifactRepo{q: t.q}
	}
	return t.artifacts
}

func (t *tx) Audit() app.AuditRepo {
	if t.audit == nil {
		t.audit = &auditRepo{q: t.q}
	}
	return t.audit
}

func (t *tx) Settings() app.SettingsRepo {
	if t.settings == nil {
		t.settings = &settingsRepo{q: t.q}
	}
	return t.settings
}

// ---- 时间戳与参数辅助 -------------------------------------------------------

// micro 是计划 T3 要求 8 的编码：UTC 微秒整数。
func micro(t time.Time) int64 { return domain.Time(t).UnixMicro() }

// fromMicro 是 micro 的逆运算。
func fromMicro(v int64) time.Time { return time.UnixMicro(v).UTC() }

// microPtr 把可选时间转为可绑定的 NULL/整数。
func microPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return micro(*t)
}

// timeFromNull 把可空整数列转为可选时间。
func timeFromNull(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMicro(v.Int64)
	return &t
}

// placeholders 生成 "?,?,?" 片段；n==0 返回空串。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// idArgs 把类型化 ID 切片转成绑定参数。
func idArgs[T ~string](ids []T) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// ---- 错误映射 ---------------------------------------------------------------

// errNotFound 报告是否为 sql.ErrNoRows。
func errNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// Bindings 返回绑定仓储。
//
// 绑定是独立小表且只在管理用例里使用，因此不挂到 app.Tx 上（避免强迫所有
// 测试桩实现它）；调用方拿 *DB 直接用即可。
func (db *DB) Bindings() app.BindingRepo { return &bindingRepo{q: db.sql} }
