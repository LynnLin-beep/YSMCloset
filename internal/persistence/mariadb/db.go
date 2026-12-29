// Package mariadb 是 app.Store / app.Tx / app.BindingRepo 的 MariaDB 适配器：
// 迁移、仓储、可见性 SQL 与词元检索。
//
// 与 sqlite 适配器（internal/persistence/sqlite，保留但将弃用）逐条等价，差异只出现在
// 方言层，集中在下面这份清单里：
//
//  1. 连接：go-sql-driver/mysql（纯 Go），unix socket DSN。连接池允许并发
//     （SetMaxOpenConns(16)），不再需要 sqlite 的单写连接。
//  2. RowsAffected 语义：驱动开启 ClientFoundRows，使 UPDATE 返回「匹配行数」
//     而不是「改变行数」——否则「把 enabled 设成当前值」这类同值 UPDATE 会被
//     误判成 ErrNotFound（sqlite 返回的也是匹配行数）。副作用是
//     INSERT ... ON DUPLICATE KEY UPDATE 无法再用 affected rows 区分插入/已存在，
//     因此需要该判定的三处（Jobs.Enqueue、Models.Create、Tags.AddAlias）改为
//     「普通 INSERT + 捕获 1062」后回查既有行。
//  3. 字符集/排序：表级 utf8mb4 + utf8mb4_bin（大小写敏感、二进制比较）。归一仍由
//     internal/textnorm 统一完成，数据库不做第二套归一。
//  4. 检索：MariaDB 没有 FTS5，也不用 FULLTEXT/ngram（InnoDB 全文不支持 MySQL 的
//     WITH PARSER ngram）。改为词元表 model_terms（见 terms.go）。
//  5. 作业去重：没有部分唯一索引，用 PERSISTENT 生成列 dedupe_active + UNIQUE。
//  6. 长文本唯一键：root.path / sources.rel_path 用 SHA2 生成列承载 UNIQUE。
//  7. ON CONFLICT DO NOTHING → INSERT ... ON DUPLICATE KEY UPDATE <pk>=<pk>
//     （不用 INSERT IGNORE：它会吞掉其它错误）。
//  8. 时间戳仍是 UTC 微秒整数（BIGINT），micro/fromMicro 语义与 sqlite 相同。
//  9. WithTx 仍禁止嵌套（尽早暴露「事务里再开事务」的 bug），但允许连接池并发。
//  10. 死锁重试在**事务边界**：InnoDB 的 1213 会回滚整个事务，因此 WithTx 对
//     1213/1205 重跑整个回调（最多 txRetryAttempts 次，带抖动退避），而不是在事务内
//     重试单条语句。代价是回调必须「可安全重跑」——不要在回调里做不可撤销的外部副作用。
//
// 事务隔离沿用 InnoDB 默认 REPEATABLE READ，不改全局隔离级别；Claim 与入队去重
// 回查使用锁定读（FOR UPDATE [SKIP LOCKED]），因为快照读可能看不到并发事务刚提交的行。
package mariadb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	// pingTimeout 是 Open 内建连接的上限。
	pingTimeout = 5 * time.Second
	// migrateTimeout 是 Open 内迁移的上限（DDL 可能包含建索引，比 ping 宽）。
	migrateTimeout = 60 * time.Second
	// maxOpenConns 允许并发事务；租约与去重靠行锁/CAS 而不是单连接串行化。
	maxOpenConns = 16
	maxIdleConns = 16
	// connMaxLifetime / connMaxIdleTime 主动轮换空闲连接，避免长时间闲置后撞上
	// MariaDB wait_timeout 或中间代理断连产生 invalid connection / EOF。
	connMaxLifetime = 30 * time.Minute
	connMaxIdleTime = 5 * time.Minute
)

// DB 实现 app.Store。*DB 可直接传给 internal/app 组合根。
type DB struct {
	sql *sql.DB
	// noGroupHead 是物化组头读路径的**反向**开关（零值 = 用物化，见 db_grouphead.go）。
	noGroupHead bool
	// groupHeadRatio 是"需要补正的组占总组数"的比例阈值（百分比；0 ⇒ 默认 50，见 db_grouphead.go）。
	groupHeadRatio int
	// facetLimit 是分面并行的一组**不可变**快照（并发上限 + 信号量 + 专用连接池）。
	//
	// 为什么整组替换、而不是三个字段各写一次：SetFacetParallelism、Close 与"每次开事务
	// 的读者"之间没有同步。分成三个字段时存在撕裂窗口——读者可能读到新的 facetSem 配旧的
	// pool，或读到已经 Close 的 pool（`sql: database is closed`）。一个 atomic.Pointer
	// 换一次，读者要么看到旧的完整组、要么看到新的完整组。
	facetLimit atomic.Pointer[facetLimit]
	// headFallback 统计"回退集太大、整条请求退回现算"的次数（见 grouphead.go）。
	//
	// 为什么要计数：退回现算是**正确但慢**（1.6–3 倍）的路径，触发条件取决于数据形状
	// （受限标签比例、关键词选择性），不会报错、也不出现在任何响应里。没有这个计数，
	// "物化组头在某类库上悄悄失效"只能靠人怀疑然后去量——ADR 0008 的规模悬崖就是
	// 这样被发现的，代价是一整轮测量。要暴露给运维（doctor）与压测（cachewatch）。
	headFallback atomic.Int64
	// facetPool 是**独立**于事务池的分面并行连接池，容量恰好等于 facetParallel。
	//
	// 为什么必须独立（不是"从主池借"）：并行批在调用方**持有事务**时发出。若与事务
	// 共用主池，并发重建达到池容量时会出现"每个重建都攥着一条事务连接、又都在等一条
	// 空闲连接"——连接池没有超时，直接挂死。两个池不相交，这个环就不可能形成：
	// facetSem 的名额数 == facetPool 的连接数，拿到名额的一方必定能拿到连接。
	facetPool *sql.DB
}

// defaultFacetParallelism 是分面分批的默认并发上限。
//
// 4 不是"越多越好"：50k×2（25,000 个代表、25 批）实测 —— 串行 267 ms、
// 2 并发 136 ms、4 并发 84 ms、8 并发 82.5 ms。4 之后就没有增益了（本机 4 核），
// 再高的并发只会占更多连接池名额。池是 16 条，4 个名额保证"多个重建并发"时也不会抽干。
const defaultFacetParallelism = 4

// facetLimit 是分面并行的不可变快照：并发上限、限流信号量、专用连接池。
//
// pool 为 nil 表示"没有可用的并行池"（尚未打开或已 Close），读者据此退回串行。
type facetLimit struct {
	parallel int
	sem      chan struct{}
	pool     *sql.DB
}

// facetParallelism 返回生效的并发上限。
func (db *DB) facetParallelism() int {
	if db == nil {
		return defaultFacetParallelism
	}
	if lim := db.facetLimit.Load(); lim != nil && lim.parallel > 0 {
		return lim.parallel
	}
	return defaultFacetParallelism
}

// SetFacetParallelism 设置分面分批的并发上限（0/负值 ⇒ 默认 4；1 ⇒ 串行）。
//
// 与 SetGroupHeadLimit 同一类旋钮：**性能开关**，跨进程配置走 YSMCLOSET_FACET_PARALLEL（wire 读取）。
// 关到 1 时行为与旧版逐字节相同（同一批 SQL、同一条连接），用于对照与排障。
//
// 可在运行期调用（与查询并发安全）：它整组替换 facetLimit 快照，正在飞的请求继续用
// 它们取到的旧快照。注意旧的 sem 通道不会被打断——瞬间在飞的分批数上限是
// max(旧 parallel, 新 parallel)，随后收敛到新值。
func (db *DB) SetFacetParallelism(n int) {
	if db == nil {
		return
	}
	if n <= 0 {
		n = defaultFacetParallelism
	}
	prev := db.facetLimit.Load()
	var pool *sql.DB
	if prev != nil {
		pool = prev.pool
	}
	if pool != nil {
		pool.SetMaxOpenConns(n)
		pool.SetMaxIdleConns(n)
	}
	db.facetLimit.Store(&facetLimit{parallel: n, sem: make(chan struct{}, n), pool: pool})
}

var _ app.Store = (*DB)(nil)

// Open 打开 DSN 指向的数据库（库必须已存在）、应用挂起的迁移，返回可用的 *DB。
//
// DSN 形如 "ysmcloset:ysmcloset@unix(/path/mysqld.sock)/ysmcloset?parseTime=false&loc=UTC&multiStatements=true"。
// 连接参数会被规范化：ClientFoundRows 强制开启（见包注释第 2 条），
// 连接排序规则缺省为 utf8mb4_bin。
func Open(dsn string) (*DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("mariadb: empty DSN")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("mariadb: parse DSN: %w", err)
	}
	cfg.ClientFoundRows = true
	if cfg.Collation == "" || cfg.Collation != "utf8mb4_bin" {
		cfg.Collation = "utf8mb4_bin"
	}
	if cfg.Loc == nil {
		cfg.Loc = time.UTC
	}
	pool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, fmt.Errorf("mariadb: open: %w", err)
	}
	pool.SetMaxOpenConns(maxOpenConns)
	pool.SetMaxIdleConns(maxIdleConns)
	pool.SetConnMaxLifetime(connMaxLifetime)
	pool.SetConnMaxIdleTime(connMaxIdleTime)

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("mariadb: ping: %w", err)
	}

	mctx, mcancel := context.WithTimeout(context.Background(), migrateTimeout)
	defer mcancel()
	if err := applyMigrations(mctx, pool, time.Now().UTC()); err != nil {
		_ = pool.Close()
		return nil, err
	}
	facetPool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("mariadb: open facet pool: %w", err)
	}
	n := defaultFacetParallelism
	facetPool.SetMaxOpenConns(n)
	facetPool.SetMaxIdleConns(n)
	facetPool.SetConnMaxLifetime(connMaxLifetime)
	facetPool.SetConnMaxIdleTime(connMaxIdleTime)
	// 分面池用**自己的**超时上下文：上面那个 ctx 已经带着主池的 deadline，
	// 而迁移可能把这段时间花光（实测 11 s 的用例里它会过期），复用它会让 Open
	// 在"主池好好的"情况下报 "ping facet pool: context deadline exceeded"。
	fctx, fcancel := context.WithTimeout(context.Background(), pingTimeout)
	defer fcancel()
	if err := facetPool.PingContext(fctx); err != nil {
		_ = facetPool.Close()
		_ = pool.Close()
		return nil, fmt.Errorf("mariadb: ping facet pool: %w", err)
	}

	db := &DB{sql: pool}
	db.facetLimit.Store(&facetLimit{parallel: n, sem: make(chan struct{}, n), pool: facetPool})
	return db, nil
}

// Close 释放底层连接池。
func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	if prev := db.facetLimit.Swap(&facetLimit{parallel: db.facetParallelism()}); prev != nil && prev.pool != nil {
		// 先换快照再关池：换完之后新的读者只会看到 pool=nil（退回串行），
		// 不会拿到一个正在被关闭的池。
		_ = prev.pool.Close()
	}
	return db.sql.Close()
}

// Ping 检查数据库可达（启动自检与 readiness 探针使用）。
func (db *DB) Ping(ctx context.Context) error {
	if db == nil || db.sql == nil {
		return fmt.Errorf("mariadb: not open")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return db.sql.PingContext(ctx)
}

// Stats 暴露**事务池**统计。
func (db *DB) Stats() sql.DBStats { return db.sql.Stats() }

// FacetPoolStats 暴露分面并行池统计（与 Stats 分开：两条池的容量与占用水位不同，
// 混在一起看不出"分面在等连接"还是"请求在等事务连接"）。
func (db *DB) FacetPoolStats() sql.DBStats {
	if db == nil {
		return sql.DBStats{}
	}
	lim := db.facetLimit.Load()
	if lim == nil || lim.pool == nil {
		return sql.DBStats{}
	}
	return lim.pool.Stats()
}

type txCtxKey struct{}

const (
	// txRetryAttempts 是事务的总尝试次数（含首次）。
	//
	// 原为 3（首次 + 2 次重试），2026-11-30 实测不够（见 docs/adr/0004 的现场：
	// ysmcloset-bench 4 写手灌库在 2,600 模型处三次尝试全撞死，整次灌库中断）。用
	// .toolchain/tmp/deadlocklab 在真实表上复刻"整段删 + 整段插"的写负载（8 写手 ×
	// 40 事务 × 25 模型 × 50 词元，3 轮）后，两种失败率的对比是决定性的：
	//
	//	attempts=3 无抖动：失败 16/960（1.67%），首轮 1213 命中 72 次
	//	attempts=3 抖动10ms：失败 7/960（0.73%），首轮 43 次
	//	attempts=5 无抖动：失败 0/960，首轮 28 次
	//	attempts=5 抖动10ms：失败 0/960，首轮 22 次
	//
	// 5 次且带抖动是唯一"零失败"且死锁次数最少的组合；墙钟与 3 次无抖动相同
	// （7.31 s vs 7.34 s）——重试只在真发生冲突时付费，不拖慢正常写。
	txRetryAttempts = 5
	// txRetryBaseDelay 是退避基数：第 1 次重试前 10ms、第 2 次前 20ms……最多 40ms。
	txRetryBaseDelay = 10 * time.Millisecond
	// txRetryJitter 是退避抖动上界：实际等待 = retry×base + rand(0..jitter)。
	//
	// 为什么必须有抖动：没有它时**输家会同步重撞**——N 个写手同时拿到 1213，
	// 都睡 10ms，再同时醒来抢同一批行，于是第二次尝试又撞。抖动把重撞概率摊开，
	// 实测（同上）首轮死锁次数从 72 降到 43（3 次档）、28 降到 22（5 次档）。
	txRetryJitter = 10 * time.Millisecond
)

// txRetryBackoff 返回第 retry 次重试前的等待时间（retry 从 1 开始）。
//
// 线性小退避 + 抖动而不是指数退避：死锁的双方都在等对方放锁，稍等即可让其中一方
// 先跑完；指数退避会把延迟直接加到请求上（第 4 次重试就要等 80ms）。抖动只影响
// "谁先醒"，不影响单次等待的量级。
func txRetryBackoff(retry int) time.Duration {
	if retry < 1 {
		retry = 1
	}
	d := time.Duration(retry) * txRetryBaseDelay
	if txRetryJitter > 0 {
		d += rand.N(txRetryJitter)
	}
	return d
}

// retryTx 是事务级重试驱动器：fn 每被调用一次就代表「一次完整的事务尝试」
// （开事务 → 跑业务回调 → 提交/回滚），返回可重试的锁冲突时整段重跑。
//
// 为什么重试必须上移到事务边界，而不是在事务内重试单条语句：InnoDB 检测到死锁后
// 回滚的是**整个事务**（报 1213 之后那条连接上已经没有活事务了）。在事务内重试
// 单条语句，只会在一个「已回滚/半死」的事务里继续执行——既救不了这次操作，还会让
// 事务里后续的语句都跑在死事务上（表现为莫名其妙的 1205/1206 或静默丢写）。
//
// 参数约定：attempts 含首次（<1 视为 1）；backoff 给出第 retry 次重试前的等待，
// 传 nil 表示不退避；ctx 为 nil 视为不取消。仅 isDeadlock 认定的错误才重试，
// 其它错误与 ctx 取消都立即返回——返回的是调用方最后一次拿到的错误（不换成
// ctx.Err），让上层仍能按 SQL 错误码分类。
func retryTx(attempts int, backoff func(retry int) time.Duration, ctx context.Context, fn func() error) error {
	if attempts < 1 {
		attempts = 1
	}
	var err error
	for try := 1; try <= attempts; try++ {
		if err = fn(); err == nil {
			return nil
		}
		if !isDeadlock(err) || try == attempts {
			return err
		}
		if ctx != nil {
			if ctx.Err() != nil {
				return err
			}
			if backoff != nil {
				if d := backoff(try); d > 0 {
					timer := time.NewTimer(d)
					select {
					case <-ctx.Done():
						timer.Stop()
						return err
					case <-timer.C:
					}
				}
			}
		}
	}
	return err
}

// WithTx 在单个事务中执行 fn；fn 返回错误则回滚。
//
// 与 sqlite 版一致：嵌套调用直接返回错误而不是死锁——事务里再开事务会把
// 「读判定与写同快照」这一约束悄悄破坏掉。
//
// 死锁重试发生在**事务边界**：fn 返回 1213（死锁）/1205（锁等待超时）时，
// 本次事务已整体回滚，WithTx 会重新开事务并重跑整个 fn，最多 txRetryAttempts 次
// （见 retryTx 的注释：事务内重试单条语句在 InnoDB 下没有意义）。
//
// fn 的契约：**必须可安全重跑**——只做数据库操作或幂等的外部读；不要在 fn 里做
// 不可撤销的外部副作用（改文件名、发消息、扣款），否则重跑会把副作用再做一遍。
// 现有调用点满足：文件改名在事务外（scanner/filenames.go）、下载是只读、
// 审计随事务回滚。
//
// 重试只发生在最外层：嵌套调用在进 retryTx 之前就被拒绝，内层错误一路返回给
// 最外层，由最外层决定是否整事务重跑。
func (db *DB) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(txCtxKey{}) != nil {
		return fmt.Errorf("mariadb: WithTx must not be nested")
	}
	return retryTx(txRetryAttempts, txRetryBackoff, ctx, func() error {
		return db.runTx(ctx, fn)
	})
}

// runTx 是单次事务尝试：开事务、跑 fn、提交；任何非提交路径都回滚。
func (db *DB) runTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	sqlTx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("mariadb: begin: %w", err)
	}
	var facetPool *sql.DB
	var facetSem chan struct{}
	if lim := db.facetLimit.Load(); lim != nil {
		facetPool, facetSem = lim.pool, lim.sem
	}
	t := &tx{
		q: sqlTx, sqlTx: sqlTx, noGroupHead: db.noGroupHead, groupHeadRatio: db.groupHeadRatio,
		headFallback: &db.headFallback,
		pool:         facetPool, facetSem: facetSem,
	}

	// 无论以何种方式离开（正常返回、返回错误、panic、runtime.Goexit），
	// 只要没提交就必须回滚。
	//
	// 为什么不能只在 panic 分支回滚：测试里的 t.Fatalf 触发的是 runtime.Goexit，
	// 不是 panic；旧写法会让事务一直开着，连接带着未提交事务回到池里，
	// 持有元数据锁 → 之后任何 DROP/ALTER 都会无限等待（实测把测试套件卡死 5 分钟）。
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
		return fmt.Errorf("mariadb: commit: %w", err)
	}
	committed = true
	return nil
}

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
	// pool / facetSem 下传给 modelRepo，供分面分批并行使用（见 search.go）。
	pool     *sql.DB
	facetSem chan struct{}

	identities *identityRepo
	sessions   *sessionRepo
	models     *modelRepo
	revisions  *revisionRepo
	tags       *tagRepo
	policies   *policyRepo
	roots      *rootRepo
	sources    *sourceRepo
	jobs       *jobRepo
	artifacts  *artifactRepo
	audit      *auditRepo
	settings   *settingsRepo

	// noGroupHead 让事务内的 modelRepo 继承 DB 的物化组头开关（见 db_grouphead.go）。
	noGroupHead bool
	// groupHeadRatio 同理：继承 DB 上的比例阈值配置。
	groupHeadRatio int
	// headFallback 同理：指向 DB 上的计数器（指针共享，不是拷贝）。
	headFallback *atomic.Int64
}

var _ app.Tx = (*tx)(nil)

func (t *tx) Identities() app.IdentityRepo { return &identityRepo{q: t.q} }
func (t *tx) Sessions() app.SessionRepo    { return &sessionRepo{q: t.q} }
func (t *tx) Models() app.ModelRepo {
	return &modelRepo{
		q: t.q, noGroupHead: t.noGroupHead, groupHeadRatio: t.groupHeadRatio,
		headFallback: t.headFallback,
		pool:         t.pool, facetSem: t.facetSem,
	}
}
func (t *tx) Groups() app.GroupRepo       { return &groupRepo{q: t.q} }
func (t *tx) Revisions() app.RevisionRepo { return &revisionRepo{q: t.q} }
func (t *tx) Tags() app.TagRepo           { return &tagRepo{q: t.q} }
func (t *tx) Policies() app.PolicyRepo    { return &policyRepo{q: t.q} }
func (t *tx) Roots() app.RootRepo         { return &rootRepo{q: t.q} }
func (t *tx) Sources() app.SourceRepo     { return &sourceRepo{q: t.q} }
func (t *tx) Jobs() app.JobRepo           { return &jobRepo{q: t.q} }
func (t *tx) Artifacts() app.ArtifactRepo { return &artifactRepo{q: t.q} }
func (t *tx) Audit() app.AuditRepo        { return &auditRepo{q: t.q} }
func (t *tx) Settings() app.SettingsRepo  { return &settingsRepo{q: t.q} }

// querierOf 取出事务内部的 querier，供同包辅助函数（词元重算等）复用同一事务。
func querierOf(t app.Tx) (querier, error) {
	mtx, ok := t.(*tx)
	if !ok || mtx == nil || mtx.q == nil {
		return nil, fmt.Errorf("mariadb: ReindexModel requires a transaction from this adapter")
	}
	return mtx.q, nil
}

// Bindings 返回绑定仓储。
//
// 绑定是独立小表且只在管理用例里使用，因此不挂到 app.Tx 上（与 sqlite 版同形，
// 避免强迫所有测试桩实现它）；调用方拿 *DB 直接用即可。
func (db *DB) Bindings() app.BindingRepo { return &bindingRepo{q: db.sql} }

// ReindexModel 在给定事务内重算一个模型的检索词元。
//
// 用途：标签改名/合并后重算（本包内部已接线）、以及跨适配器等价性测试里重建索引。
// tx 必须是本适配器产生的事务（WithTx 回调里拿到的那个）。
func ReindexModel(ctx context.Context, tx app.Tx, id domain.ModelID) error {
	q, err := querierOf(tx)
	if err != nil {
		return err
	}
	return recomputeTerms(ctx, q, id)
}

// ReindexAll 重算全部模型的检索词元，返回处理的模型数。
//
// 不走外部 Tx：按批（reindexBatch）各开一个短事务，避免大目录下单个事务持锁过久。
// 主要给运维与跨适配器等价性测试用（灌数据后重建索引）。
func (db *DB) ReindexAll(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	total := 0
	after := domain.ModelID("")
	for {
		var batch []domain.ModelID
		rows, err := db.sql.QueryContext(ctx,
			`SELECT id FROM models WHERE id > ? ORDER BY id ASC LIMIT ?`, string(after), reindexBatch)
		if err != nil {
			return total, fmt.Errorf("mariadb: reindex scan: %w", err)
		}
		for rows.Next() {
			var id domain.ModelID
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return total, fmt.Errorf("mariadb: reindex scan: %w", err)
			}
			batch = append(batch, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return total, fmt.Errorf("mariadb: reindex scan: %w", err)
		}
		rows.Close()
		if len(batch) == 0 {
			return total, nil
		}
		err = db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			for _, id := range batch {
				if err := ReindexModel(ctx, tx, id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		total += len(batch)
		after = batch[len(batch)-1]
	}
}

// ---- 时间戳与参数辅助 -------------------------------------------------------

// micro 是 UTC 微秒整数编码（与 sqlite 适配器一致）。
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

// escapeLike 转义 LIKE 通配符（MariaDB 里反斜杠本身也是字符串转义，SQL 侧统一写
// ESCAPE '\\'，即一个反斜杠）。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// normalizeLimit 统一分页上限：非正数取默认值，过大则封顶，避免无界查询。
func normalizeLimit(limit int) int {
	const (
		defaultLimit = 50
		maxLimit     = 500
	)
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

// ---- 错误映射 ---------------------------------------------------------------

// errNotFound 报告是否为 sql.ErrNoRows。
func errNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// mysqlErrCode 取出驱动错误的数字码（非驱动错误返回 0）。
func mysqlErrCode(err error) uint16 {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number
	}
	return 0
}

// isDuplicateKey 报告是否唯一键冲突（ER_DUP_ENTRY / ER_DUP_ENTRY_WITH_KEY_NAME）。
func isDuplicateKey(err error) bool {
	switch mysqlErrCode(err) {
	case 1062, 1586:
		return true
	}
	return false
}

// scanner 是 *sql.Row / *sql.Rows 的公共最小接口。
type scanner interface{ Scan(dest ...any) error }

// isDeadlock 判断是否为可重试的锁冲突（死锁 1213 / 锁等待超时 1205）。
//
// 只给 retryTx 用：它判断的是「这次事务尝试要不要整段重跑」，不是在事务内
// 重试单条语句（见 retryTx 注释）。
func isDeadlock(err error) bool {
	if err == nil {
		return false
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1213 || me.Number == 1205
	}
	msg := err.Error()
	return strings.Contains(msg, "Error 1213") || strings.Contains(msg, "Error 1205") ||
		strings.Contains(msg, "Deadlock found") || strings.Contains(msg, "Lock wait timeout")
}
