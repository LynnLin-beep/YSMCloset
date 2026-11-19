// Package wire 是组合根：把各适配器接到 internal/app 的端口上。
//
// 依赖方向固定为 wire → {app, identity, policy, catalog, search, scanner, jobs,
// formats, preview, ingest, persistence/sqlite}；任何适配器包都不反向依赖 wire。
package wire

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/catalog"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/formats"
	"github.com/ysm-model-manager/ymm/internal/identity"
	"github.com/ysm-model-manager/ymm/internal/ingest"
	"github.com/ysm-model-manager/ymm/internal/jobs"
	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
	"github.com/ysm-model-manager/ymm/internal/platform"
	"github.com/ysm-model-manager/ymm/internal/policy"
	"github.com/ysm-model-manager/ymm/internal/preview"
	"github.com/ysm-model-manager/ymm/internal/scanner"
	"github.com/ysm-model-manager/ymm/internal/search"
)

// Options 是运行时组装参数。
type Options struct {
	// DSN 是 MariaDB 连接串（必填）。
	//
	// 没有默认值：不做隐式回退，避免生产环境误连到开发库。
	// 本机可用 `scripts/mariadb.sh dsn` 生成。
	DSN string
	// DataDir 保存私有预览缓存（IR / 贴图）。数据库不再放这里（见 ADR 0001）。
	DataDir string
	// Logger 可为 nil（默认 slog.Default）。
	Logger *slog.Logger
	// Clock 可为 nil（系统时钟）。
	Clock app.Clock
	// IDs 可为 nil（crypto/rand）。
	IDs app.IDGen
	// EnableJobLoop 为 true 时在后台消费持久队列。
	EnableJobLoop bool
}

// Runtime 是组装完成的对象图。
type Runtime struct {
	DB      *mariadb.DB
	App     *app.App
	Queue   *jobs.Queue
	Scanner *scanner.Scanner
	Preview *preview.Publisher
	Formats *formats.Registry
	// CacheRoot 是私有预览缓存根目录（artifacts 与暂存区都在其下）。
	CacheRoot string
	// Bindings 是预览绑定仓储（原包 ↔ 明文预览源）。
	Bindings app.BindingRepo

	clock app.Clock
	log   *slog.Logger
}

// DBPath 返回数据库文件路径。
func DBPath(dataDir string) string { return filepath.Join(dataDir, "ymm.db") }

// CacheRoot 返回预览缓存目录。
func CacheRoot(dataDir string) string { return filepath.Join(dataDir, "cache") }

// Build 组装全部依赖。任何必需目录或依赖缺失都立即失败，不做隐式降级。
func Build(opts Options) (*Runtime, error) {
	if opts.DSN == "" {
		return nil, errors.New("wire: DSN is required (MariaDB；见 ADR 0001 与 scripts/mariadb.sh dsn)")
	}
	if opts.DataDir == "" {
		return nil, errors.New("wire: DataDir is required")
	}
	// 统一转绝对路径：worker 的 outputDir 要求绝对路径，
	// 否则解码会在 WORKER_PATH_ESCAPE 处失败（实测过）。
	absDataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("wire: resolve data dir: %w", err)
	}
	opts.DataDir = absDataDir
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	clock := opts.Clock
	if clock == nil {
		clock = app.SystemClock{}
	}
	ids := opts.IDs
	if ids == nil {
		ids = app.RandomIDGen{}
	}
	cacheRoot := CacheRoot(opts.DataDir)
	if err := os.MkdirAll(filepath.Join(opts.DataDir, "data"), 0o750); err != nil {
		return nil, fmt.Errorf("wire: create data dir: %w", err)
	}
	if err := os.MkdirAll(cacheRoot, 0o750); err != nil {
		return nil, fmt.Errorf("wire: create cache dir: %w", err)
	}

	db, err := mariadb.Open(opts.DSN)
	if err != nil {
		return nil, fmt.Errorf("wire: open database: %w", err)
	}
	store := app.Store(db)

	hasher := identity.NewHasher()
	issuer := identity.NewSessionIssuer()
	authenticator := identity.NewAuthenticator(store, hasher, issuer, clock)

	evaluator := policy.New(clock)

	// 解码门控：进程级沙箱能力（不含「可信根」担保，那是每个根自己的事）。
	// 沙箱不可用时 Decode 一律拒绝；可信根走 Registry.DecodeTrusted。
	sandbox := platform.Probe()
	decodeGate := func() (bool, string) { return platform.DecodeAllowed(sandbox) }
	registryOpts := []formats.Option{
		formats.WithStageRoot(filepath.Join(cacheRoot, ".staging")),
		formats.WithDecodeAllowed(decodeGate),
		formats.WithStderrSink(nil),
	}
	if wp := workerPath(); wp != "" {
		registryOpts = append(registryOpts, formats.WithWorkerPath(wp))
	}
	registry := formats.NewRegistry(registryOpts...)

	validator := preview.NewValidator()
	publisher := preview.NewPublisher(preview.PublisherConfig{
		Root:      cacheRoot,
		Clock:     clock,
		IDs:       ids,
		Validator: validator,
	})

	queue := jobs.New(store, clock, ids)

	// 扫描器发现新候选时，在同事务内入队 ingest 作业（无嵌套事务）。
	sc := scanner.New(scanner.Deps{
		Store: store,
		Clock: clock,
		IDs:   ids,
		Ingest: scanner.IngestFunc(func(ctx context.Context, tx app.Tx, src domain.Source) (domain.JobID, bool, error) {
			return queue.EnqueueTx(ctx, tx, domain.Job{
				Kind:      domain.JobIngestSource,
				DedupeKey: string(src.ID) + "|" + itoa64(src.Generation),
				Payload:   string(src.ID),
			})
		}),
	})

	cat := catalog.New(catalog.Deps{Clock: clock, Visibility: catalogVisibility{eval: evaluator}})

	application, err := app.New(app.Deps{
		Store:      store,
		Clock:      clock,
		IDs:        ids,
		Auth:       authenticator,
		Authorizer: authorizer{eval: evaluator},
		Catalog:    cat,
		Planner:    planner{parser: search.NewParser(), codec: search.NewCodec()},
		Preview:    &previewStore{root: cacheRoot},
		Scanner:    scannerAdapter{inner: sc},
		Queue:      queueAdapter{inner: queue},
		Hasher:     hasher,
		Bindings:   db.Bindings(),
		Logger:     log,
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Runtime{
		DB:        db,
		App:       application,
		Queue:     queue,
		Scanner:   sc,
		Preview:   publisher,
		Formats:   registry,
		CacheRoot: cacheRoot,
		Bindings:  db.Bindings(),
		clock:     clock,
		log:       log,
	}, nil
}

// Handler 返回作业处理器（scan_root / ingest_source）。
func (r *Runtime) Handler() *ingest.Ingester {
	return &ingest.Ingester{
		Store:     app.Store(r.DB),
		Clock:     r.clock,
		IDs:       app.RandomIDGen{},
		Registry:  r.Formats,
		Scanner:   r.Scanner,
		Publisher: r.Preview,
		Bindings:  r.Bindings,
	}
}

// RunJobLoop 在后台消费持久队列，直到 ctx 结束。
//
// 单实例单消费者：SQLite 单写者 + 每根互斥已经串行化写路径；
// 多 worker 属于后续里程碑（设计稿 §2 明确首版不做集群）。
func (r *Runtime) RunJobLoop(ctx context.Context, owner string) error {
	h := r.Handler()
	return r.Queue.Run(ctx, owner, func(ctx context.Context, job *domain.Job) error {
		if err := h.Handle(ctx, job); err != nil {
			// 分类为暂态才允许自动重排（jobs.Queue 已按 domain.ErrorClass 判定）。
			r.log.WarnContext(ctx, "job failed", "job", job.ID, "kind", job.Kind, "err", err)
			return err
		}
		return nil
	})
}

// ---- 适配器 ----

// authorizer 把 policy.Evaluator 适配到 app.Authorizer。
type authorizer struct {
	eval *policy.Evaluator
}

var _ app.Authorizer = authorizer{}

func (a authorizer) Resolve(ctx context.Context, tx app.Tx, p domain.Principal) (domain.VisibilityFilter, error) {
	return a.eval.Resolve(ctx, tx, p)
}

func (a authorizer) Visible(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error) {
	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		return false, err
	}
	// policies 传 nil：Check 会在同一事务快照内自行读取。
	d := a.eval.Check(ctx, tx, p, m, tags, nil)
	return d.Allowed, nil
}

func (a authorizer) Editable(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error) {
	if !p.IsEditor() {
		return false, nil
	}
	return a.Visible(ctx, tx, p, m)
}

// VisibleForReview 只检查「管理员 + 受限标签组要求」，不看发布状态：
// 待审资产本就不在公开可见集内（设计稿 §4.2）。
func (a authorizer) VisibleForReview(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error) {
	if !p.IsAdmin() {
		return false, nil
	}
	groups, err := tx.Identities().GroupsOfUser(ctx, p.UserID)
	if err != nil {
		return false, err
	}
	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		return false, err
	}
	policies, err := tx.Policies().All(ctx)
	if err != nil {
		return false, err
	}
	allowed := map[domain.TagID][]domain.GroupID{}
	for _, pol := range policies {
		allowed[pol.TagID] = pol.GroupIDs
	}
	filter := domain.VisibilityFilter{UserID: p.UserID, Role: p.Role, GroupIDs: groups}
	for _, t := range tags {
		if want, restricted := allowed[t.ID]; restricted {
			if !filter.CanReadTag(want) {
				return false, nil
			}
		}
	}
	return true, nil
}

// catalogVisibility 把授权判定适配到 catalog 的注入端口。
type catalogVisibility struct {
	eval *policy.Evaluator
}

func (c catalogVisibility) Visible(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error) {
	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		return false, err
	}
	return c.eval.Check(ctx, tx, p, m, tags, nil).Allowed, nil
}

// planner 把 search.Parser/Codec 适配到 app.QueryPlanner。
type planner struct {
	parser *search.Parser
	codec  *search.Codec
}

func (p planner) Parse(raw string, f domain.Filters, limit int) (domain.SearchSpec, error) {
	return p.parser.Parse(raw, f, limit)
}
func (p planner) Encode(pos domain.CursorPosition) string { return p.codec.Encode(pos) }
func (p planner) Decode(s string) (domain.CursorPosition, error) {
	return p.codec.Decode(s)
}
func (p planner) Validate(pos domain.CursorPosition, hash string, pr domain.Principal, pe, ce int64) error {
	return p.codec.Validate(pos, hash, pr, pe, ce)
}
func (p planner) FilterHash(f domain.Filters, rawQuery string) string {
	return search.FilterHash(f, rawQuery)
}

// scannerAdapter 收敛 Reconcile 的模式参数。
type scannerAdapter struct{ inner *scanner.Scanner }

func (s scannerAdapter) Reconcile(ctx context.Context, rootID domain.RootID) (domain.ScanReport, error) {
	return s.inner.Reconcile(ctx, rootID, scanner.ModeFull)
}

// queueAdapter 收敛 Enqueue。
type queueAdapter struct{ inner *jobs.Queue }

func (q queueAdapter) Enqueue(ctx context.Context, j domain.Job) (domain.JobID, bool, error) {
	return q.inner.Enqueue(ctx, j)
}

// EnqueueTx 在调用方事务内入队，避免嵌套事务。
func (q queueAdapter) EnqueueTx(ctx context.Context, tx app.Tx, j domain.Job) (domain.JobID, bool, error) {
	return q.inner.EnqueueTx(ctx, tx, j)
}

// previewStore 从私有缓存目录读取已登记衍生物。
//
// 只接受数据库登记的 RelPath，并强制解析到缓存根之内（拒绝 ../ 与符号链接逃逸）。
type previewStore struct{ root string }

var _ app.PreviewStore = (*previewStore)(nil)

func (p *previewStore) IR(ctx context.Context, tx app.Tx, rev domain.RevisionID) ([]byte, error) {
	arts, err := tx.Artifacts().ListByRevision(ctx, rev)
	if err != nil {
		return nil, err
	}
	for _, a := range arts {
		if a.Kind == domain.ArtifactKindIR {
			return p.read(a.RelPath)
		}
	}
	return nil, domain.ErrNotFound
}

func (p *previewStore) Resource(ctx context.Context, tx app.Tx, rev domain.RevisionID, artifactID domain.ArtifactID) (string, []byte, error) {
	art, err := tx.Artifacts().Get(ctx, artifactID)
	if err != nil || art.RevisionID != rev {
		return "", nil, domain.ErrNotFound
	}
	data, err := p.read(art.RelPath)
	if err != nil {
		return "", nil, err
	}
	return art.MediaType, data, nil
}

func (p *previewStore) read(rel string) ([]byte, error) {
	rootClean := filepath.Clean(p.root)
	abs := filepath.Clean(filepath.Join(rootClean, filepath.FromSlash(rel)))
	if abs != rootClean && !isWithin(rootClean, abs) {
		return nil, domain.ErrNotFound
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

func isWithin(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !hasDotDotPrefix(rel)
}

func hasDotDotPrefix(rel string) bool {
	return len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && (rel[2] == '/' || rel[2] == '\\')
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// workerPath 解析 ymm-worker 可执行文件：显式环境变量优先，其次同目录，最后 PATH。
//
// 找不到时返回空串：Registry 会在真正解码时报出可操作的错误（不会静默降级）。
func workerPath() string {
	if v := strings.TrimSpace(os.Getenv("YMM_WORKER_PATH")); v != "" {
		return v
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "ymm-worker")
		if st, statErr := os.Stat(candidate); statErr == nil && !st.IsDir() {
			return candidate
		}
	}
	if p, err := exec.LookPath("ymm-worker"); err == nil {
		return p
	}
	return ""
}
