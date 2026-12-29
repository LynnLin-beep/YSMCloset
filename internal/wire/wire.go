// Package wire 是组合根：把各适配器接到 internal/app 的端口上。
//
// 依赖方向固定为 wire → {app, identity, policy, catalog, search, scanner, jobs,
// formats, preview, ingest, persistence/sqlite}；任何适配器包都不反向依赖 wire。
package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/catalog"
	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
	"github.com/LynnLin-beep/YSMCloset/internal/identity"
	"github.com/LynnLin-beep/YSMCloset/internal/ingest"
	"github.com/LynnLin-beep/YSMCloset/internal/jobs"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
	"github.com/LynnLin-beep/YSMCloset/internal/platform"
	"github.com/LynnLin-beep/YSMCloset/internal/policy"
	"github.com/LynnLin-beep/YSMCloset/internal/preview"
	"github.com/LynnLin-beep/YSMCloset/internal/scanner"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

// Options 是运行时组装参数。
// Options 是运行时组装参数。
//
// 后端选择：DSN 非空 → MariaDB（默认，见 ADR 0001）；否则 SQLitePath 非空 → SQLite（备选）。
// 两者都为空直接报错：不做隐式回退，避免误连到意料之外的库。
type Options struct {
	// DSN 是 MariaDB 连接串（本机可用 `scripts/mariadb.sh dsn` 生成）。
	DSN string
	// SQLitePath 是 SQLite 备选后端的数据库文件路径（仅当 DSN 为空时生效）。
	// 用途：单文件部署、离线环境，以及 tests/parity 的参照实现。
	SQLitePath string
	// DataDir 保存私有预览缓存（IR / 贴图）。
	DataDir string
	// Logger 可为 nil（默认 slog.Default）。
	Logger *slog.Logger
	// Clock 可为 nil（系统时钟）。
	Clock app.Clock
	// IDs 可为 nil（crypto/rand）。
	IDs app.IDGen
	// EnableJobLoop 为 true 时在后台消费持久队列。
	EnableJobLoop bool
	// AllowPackageDownload 打开原包下载（YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD）。
	//
	// 显式字段优先于环境变量：进程内的测试与嵌入方不应靠改进程环境来配置一个用例。
	// 两处任一为真即放行（false 无法"压过"环境变量）——环境变量是部署期旋钮，
	// 运行期收紧走 roots.download_enabled（第二道开关，见 app.Config）。
	AllowPackageDownload bool
	// PackageMaxBytes 是原包下载的单包上限（YSMCLOSET_PACKAGE_MAX_BYTES，默认 512 MiB）。
	// 零值交给 app.Config 归一（<=0 回落到默认值），这里不重复定义默认值。
	PackageMaxBytes int64
}

// Backend 是存储后端标识。
type Backend string

const (
	// BackendMariaDB 是默认后端。
	BackendMariaDB Backend = "mariadb"
	// BackendSQLite 是可选备选后端。
	BackendSQLite Backend = "sqlite"
)

// Backend 报告按当前参数会选哪个后端（未配置时返回空串）。
func (o Options) Backend() Backend {
	switch {
	case strings.TrimSpace(o.DSN) != "":
		return BackendMariaDB
	case strings.TrimSpace(o.SQLitePath) != "":
		return BackendSQLite
	default:
		return ""
	}
}

// Store 是运行时持有的数据库句柄；两种后端都满足。
//
// 收敛成接口而不是具体类型的原因：后端可配置，而 cmd 只关心 Close 与 Bindings。
type Store interface {
	app.Store
	Ping(ctx context.Context) error
	Close() error
	Bindings() app.BindingRepo
}

// Runtime 是组装完成的对象图。
type Runtime struct {
	DB      Store
	App     *app.App
	Queue   *jobs.Queue
	Scanner *scanner.Scanner
	Preview *preview.Publisher
	Formats *formats.Registry
	// CacheRoot 是私有预览缓存根目录（artifacts 与暂存区都在其下）。
	CacheRoot string
	// Bindings 是预览绑定仓储（原包 ↔ 明文预览源）。
	Bindings app.BindingRepo
	// Classifier 是可选的内置 AI 模型分类服务（未配 YSMCLOSET_AI_BASE_URL/YSMCLOSET_AI_MODEL 时为 nil）。
	Classifier *classifier.Service

	clock app.Clock
	log   *slog.Logger
}

// ClassifyJobPayload 是 JobClassifyModel 持久作业的 JSON 载荷。
type ClassifyJobPayload struct {
	ModelID         domain.ModelID `json:"modelId"`
	ActorUserID     domain.UserID  `json:"actorUserId"`
	Apply           bool           `json:"apply"`
	AllowCreateTags bool           `json:"allowCreateTags"`
	MinConfidence   float64        `json:"minConfidence,omitempty"`
	UseVision       *bool          `json:"useVision,omitempty"`
}

// AIConfig 返回生效的 AI 分类器配置（供 serve、classify、mcp 与 doctor 共享唯一真源）。
func AIConfig() classifier.Config {
	return classifier.ConfigFromEnv()
}

// DBPath 返回数据库文件路径。
func DBPath(dataDir string) string { return filepath.Join(dataDir, "ysmcloset.db") }

// CacheRoot 返回预览缓存目录。
func CacheRoot(dataDir string) string { return filepath.Join(dataDir, "cache") }

// PackageTempDir 返回原包下载临时 zip 的目录（设计稿 §6：`<data-dir>/tmp`）。
func PackageTempDir(dataDir string) string { return filepath.Join(dataDir, "tmp") }

// envFlag 解析布尔型环境变量：1/true/yes/on（大小写不敏感）为真，其余（含未设置）为假。
//
// 不做 strconv.ParseBool 的原因：ParseBool 接受 "t"/"T"/"TRUE"/"0"/"f" 等一堆写法，
// 而运维文档只承诺一组；静默接受更多写法会让"我配了 on 为什么没生效"变成猜谜。
func envFlag(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// envFlagDefaultOn 解析**默认开启**的布尔开关（§12.2 的 YSMCLOSET_CACHE_SWR）：
// 只有显式写 0/false/no/off 才返回 false，未设置或其它值一律为 true。
//
// 为什么不复用 envFlag 再取反：在 envFlag 里"未设置"与"显式关"是同一个结果（false），
// 取反后会把"没配"读成"关掉"，于是 SWR 的默认值当场失效。默认开启的开关必须能
// 区分这两件事——这也正是 Config 侧用反向布尔 CacheSWRDisabled 的同一条理由。
func envFlagDefaultOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// envBytes 解析字节数型环境变量（纯十进制字节数）；未设置或非法返回 0。
//
// 非法值返回 0 而不是报错：0 会由 app.Config 归一成默认上限（512 MiB），
// 属于"配错就退回安全默认值"；若在此处报错，一个手误就会让服务起不来。
func envBytes(name string) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// firstPositive 返回第一个正数；全非正返回 0（交给下游归一成默认值）。
func firstPositive(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// envDuration 解析时长型环境变量：接受 Go 时长写法（"30s"、"1m"）与纯秒数（"45"）。
//
// 未设置、非法、非正一律返回 0（由 app.Config 归一回落到默认值）。与 envBytes 同一
// 裁决：缓存是加速手段，一个手误不该让服务起不来，也不该把缓存悄悄关掉。
func envDuration(name string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0
		}
		return d
	}
	// 纯数字按秒解释：运维文档写 "45" 与 "45s" 的意图相同，不该只认后者。
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// envCount 解析正整数型环境变量（条数、条数上限这类）；未设置/非法/非正返回 0。
func envCount(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

// CacheConfig 返回**检索缓存相关字段已按环境变量覆盖**的用例层配置（设计稿 §10、§11、§12）。
//
// 默认值来自 app.DefaultConfig()（默认值只有那一处来源），这里只做覆盖：
//   - YSMCLOSET_CACHE_DISABLED（1/true/yes/on）关闭整条缓存路径（§10 与 §11 一起关）；
//   - YSMCLOSET_CACHE_TTL（"30s" 或纯秒数）；
//   - YSMCLOSET_CACHE_SIZE（分面/总数 LRU 条数）；
//   - YSMCLOSET_CACHE_MAX_BYTES（分面/总数字节预算）；
//   - YSMCLOSET_ID_SNAPSHOT_SIZE（代表 id 快照 LRU 条数，§11.1）；
//   - YSMCLOSET_ID_SNAPSHOT_MAX_BYTES（代表 id 快照字节预算，§11.1；同时是"这份快照存不存"的门槛）；
//   - YSMCLOSET_CACHE_SWR（**默认开启**，§12.2：只有显式写 0/false/no/off 才关闭）。
//
// 单独成函数而不是内联进 Build：`ysmcloset doctor` 要打印与 serve **完全同源**的生效值，
// 而 doctor 在库连不上时也要能跑，不该为了读几个数字去组装整个 Runtime。
func CacheConfig() app.Config {
	cfg := app.DefaultConfig()
	cfg.CacheDisabled = envFlag("YSMCLOSET_CACHE_DISABLED")
	if v := envDuration("YSMCLOSET_CACHE_TTL"); v > 0 {
		cfg.CacheTTL = v
	}
	if v := envCount("YSMCLOSET_CACHE_SIZE"); v > 0 {
		cfg.CacheSize = v
	}
	if v := envBytes("YSMCLOSET_CACHE_MAX_BYTES"); v > 0 {
		cfg.CacheMaxBytes = v
	}
	if v := envCount("YSMCLOSET_ID_SNAPSHOT_SIZE"); v > 0 {
		cfg.IdSnapshotSize = v
	}
	if v := envBytes("YSMCLOSET_ID_SNAPSHOT_MAX_BYTES"); v > 0 {
		cfg.IdSnapshotMaxBytes = v
	}
	// SWR 是**默认开启**的开关，所以判"显式关"而不是判"显式开"：envFlag 把"未设置"
	// 与"设成 0"都读成 false，用它会让人以为配了 YSMCLOSET_CACHE_SWR=1 才生效——正好反了。
	// 这里只有 0/false/no/off 才关闭；其它任何值（含未设置）都保持默认的开启。
	cfg.CacheSWRDisabled = !envFlagDefaultOn("YSMCLOSET_CACHE_SWR")
	return cfg
}

// GroupHeadEnabled 报告物化组头读路径是否启用（设计稿 §14.2，默认启用）。
//
// 与 SWR 完全同一条裁决：默认开启的开关必须能区分"没配"与"显式关"，所以判 0/false/no/off
// 而不是复用 envFlag（后者把"未设置"也读成 false）。
//
// 这个函数是**唯一**的读取点：适配器开关（openStore 里的 SetGroupHead）与 app.Config 的
// 生效值都由它派生，doctor 也读同一个函数，不会出现"日志说启用、实际走现算"的分叉。
func GroupHeadEnabled() bool { return envFlagDefaultOn("YSMCLOSET_GROUP_HEAD") }

// GroupHeadRatio 返回"需要补正的组占总组数"的比例阈值（`YSMCLOSET_GROUP_HEAD_RATIO`，默认 50）。
//
// 语义与取值依据见 mariadb/grouphead.go 的 defaultCorrectionRatioPercent（ADR 0008）：
// 超过这个比例就退回现算。比例制让同一个数据形状在不同规模的库上得到同一个结论，
// 而旧的绝对行数预算（YSMCLOSET_GROUP_HEAD_LIMIT）在 50 万模型上会把快路径永久关掉。
//
// 未设置/非法/非正一律返回 0（交给适配器回落默认值）——与 envBytes/envDuration 同一裁决：
// 一个手误不该让服务起不来，也不该把物化静默关掉。
func GroupHeadRatio() int { return envCount("YSMCLOSET_GROUP_HEAD_RATIO") }

// FacetParallelism 返回分面分批的并发上限（`YSMCLOSET_FACET_PARALLEL`）。
//
// 未设置/非法/非正一律返回 0（交给适配器回落默认 4）——与 GroupHeadLimit 同一裁决。
// 设成 1 等于关掉并行（与旧版逐字节相同，用于对照与排障）。
func FacetParallelism() int { return envCount("YSMCLOSET_FACET_PARALLEL") }

// defaultJobTimeout 是单作业执行上限的默认值（30 分钟）。
//
// 依据：本机实测一次 50k 规模的全量扫描是分钟级；单包解码的输入上限是 512 MiB。
// 30 分钟对"合法但慢"留足余量，同时挡住"永远不会结束"的输入——队列在单进程里是一个
// worker 串行执行，心跳会一直续租，所以一条卡住的作业会把扫描与入库一起堵在后面。
const defaultJobTimeout = 30 * time.Minute

// JobTimeout 返回单作业执行上限（`YSMCLOSET_JOB_TIMEOUT`，默认 30m）。
//
// 取值写法：Go 时长（`30s`/`10m`）或纯秒数（`600`）；`0`/`off`/`none` 表示**不设上限**。
//
// 这是**资源保护**而不是正确性开关：超时按 quota 类失败、不自动重排（见
// jobs.Queue.WithJobTimeout）。环境变量写错（非法值）时**回落默认值**、保持保护开启——
// 一个手误不该把队列变成无上限。
func JobTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("YSMCLOSET_JOB_TIMEOUT"))
	if raw == "" {
		return defaultJobTimeout
	}
	switch strings.ToLower(raw) {
	case "0", "off", "none", "false":
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d <= 0 {
			return 0
		}
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultJobTimeout
}

// Build 组装全部依赖。任何必需目录或依赖缺失都立即失败，不做隐式降级。
func Build(opts Options) (*Runtime, error) {
	if opts.Backend() == "" {
		return nil, errors.New("wire: 需要存储后端：设置 DSN（MariaDB）或 SQLitePath（SQLite 备选）")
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
	// 原包下载的临时 zip 落地目录（<data-dir>/tmp，设计稿 §6）。
	// 必须在数据目录里（而不是系统 /tmp）：许多部署把 /tmp 挂在 tmpfs 上，
	// 512 MiB 的包会把内存挤爆；同时保证轮换/备份能按同一棵树清理。
	packageTempDir := PackageTempDir(opts.DataDir)
	if err := os.MkdirAll(packageTempDir, 0o750); err != nil {
		return nil, fmt.Errorf("wire: create package temp dir: %w", err)
	}

	db, err := openStore(opts)
	if err != nil {
		return nil, err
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

	queue := jobs.New(store, clock, ids).WithJobTimeout(JobTimeout())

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

	// 缓存配置只解释一次（doctor 也读同一个函数，两条路径不会分叉）。
	cacheCfg := CacheConfig()

	application, err := app.New(app.Deps{
		Store:        store,
		Clock:        clock,
		IDs:          ids,
		Auth:         authenticator,
		Authorizer:   authorizer{eval: evaluator},
		Catalog:      cat,
		Planner:      planner{parser: search.NewParser(), codec: search.NewCodec()},
		Preview:      &previewStore{root: cacheRoot},
		Scanner:      scannerAdapter{inner: sc},
		Queue:        queueAdapter{inner: queue},
		Hasher:       hasher,
		Bindings:     db.Bindings(),
		FilenameSync: filenameSyncAdapter{inner: sc},
		Logger:       log,
		Config: app.Config{
			// 全局开关：显式参数或环境变量，任一为真即放行；都没配就是关闭（fail-closed）。
			AllowPackageDownload: opts.AllowPackageDownload || envFlag("YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD"),
			// 上限：显式参数优先，其次环境变量，最后留给 app.Config 归一成 512 MiB。
			PackageMaxBytes: firstPositive(opts.PackageMaxBytes, envBytes("YSMCLOSET_PACKAGE_MAX_BYTES")),
			// 临时 zip 的落脚点；app 侧若拿到空串会回落到系统临时目录（仅测试路径会走到）。
			PackageTempDir: packageTempDir,
			// 检索缓存（分面/总数 §10、代表 id 快照 §11、SWR §12）：全部旋钮由 CacheConfig
			// 统一解释，默认值来自 app.DefaultConfig()，环境变量只做覆盖。
			CacheDisabled:      cacheCfg.CacheDisabled,
			CacheTTL:           cacheCfg.CacheTTL,
			CacheSize:          cacheCfg.CacheSize,
			CacheMaxBytes:      cacheCfg.CacheMaxBytes,
			IdSnapshotSize:     cacheCfg.IdSnapshotSize,
			IdSnapshotMaxBytes: cacheCfg.IdSnapshotMaxBytes,
			CacheSWRDisabled:   cacheCfg.CacheSWRDisabled,
			StaleMaxFactor:     cacheCfg.StaleMaxFactor,
			// 物化组头（§14.2）：与 openStore 里 SetGroupHead 用的是同一个函数。
			GroupHeadDisabled: !GroupHeadEnabled(),
			GroupHeadRatio:    GroupHeadRatio(),
		},
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	var aiSvc *classifier.Service
	if aiCfg := AIConfig(); aiCfg.Enabled() {
		aiSvc = classifier.NewService(application, aiCfg, nil)
	}

	return &Runtime{
		DB:         db,
		App:        application,
		Queue:      queue,
		Scanner:    sc,
		Preview:    publisher,
		Formats:    registry,
		CacheRoot:  cacheRoot,
		Bindings:   db.Bindings(),
		Classifier: aiSvc,
		clock:      clock,
		log:        log,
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
		// 分组/备注预填失败只记 warning（不拖垮 ingest），日志是它们唯一的出口。
		Log: r.log,
	}
}

// RunJobLoop 在后台消费持久队列，直到 ctx 结束。
//
// 单实例单消费者：SQLite 单写者 + 每根互斥已经串行化写路径；
// 多 worker 属于后续里程碑（设计稿 §2 明确首版不做集群）。
func (r *Runtime) RunJobLoop(ctx context.Context, owner string) error {
	h := r.Handler()
	return r.Queue.Run(ctx, owner, func(ctx context.Context, job *domain.Job) error {
		var err error
		if job.Kind == domain.JobClassifyModel {
			err = r.handleClassifyJob(ctx, job)
		} else {
			err = h.Handle(ctx, job)
		}
		if err != nil {
			// 分类为暂态才允许自动重排（jobs.Queue 已按 domain.ErrorClass 判定）。
			r.log.WarnContext(ctx, "job failed", "job", job.ID, "kind", job.Kind, "err", err)
			return err
		}
		return nil
	})
}

func (r *Runtime) handleClassifyJob(ctx context.Context, job *domain.Job) error {
	if r.Classifier == nil {
		return errors.New("ai classifier is not configured (set YSMCLOSET_AI_BASE_URL and YSMCLOSET_AI_MODEL)")
	}
	var payload ClassifyJobPayload
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		return fmt.Errorf("invalid classify_model payload: %w", err)
	}
	if payload.ModelID == "" || payload.ActorUserID == "" {
		return errors.New("classify_model payload requires modelId and actorUserId")
	}
	var p domain.Principal
	err := r.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		u, err := tx.Identities().UserByID(ctx, payload.ActorUserID)
		if err != nil {
			return err
		}
		if !u.Active || (u.Role != domain.RoleEditor && u.Role != domain.RoleAdmin) {
			return domain.ErrForbidden
		}
		groups, err := tx.Identities().GroupsOfUser(ctx, u.ID)
		if err != nil {
			return err
		}
		pe, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		p = domain.Principal{
			UserID:      u.ID,
			Username:    u.Username,
			Role:        u.Role,
			Active:      u.Active,
			Groups:      groups,
			PolicyEpoch: pe,
		}
		return nil
	})
	if err != nil {
		return err
	}
	res, err := r.Classifier.ClassifyModel(ctx, p, payload.ModelID, classifier.Options{
		Apply:           payload.Apply,
		AllowCreateTags: payload.AllowCreateTags,
		MinConfidence:   payload.MinConfidence,
		UseVision:       payload.UseVision,
	})
	if err != nil {
		// 上游 408/429/5xx、网络抖动或并发 CAS 冲突标记为暂态，交由 jobs.Queue 按退避策略重排。
		if errors.Is(err, classifier.ErrTransient) || errors.Is(err, domain.ErrPreconditionFailed) {
			return jobs.WithClass(err, domain.ErrorTransient)
		}
		return err
	}
	r.log.InfoContext(ctx, "ai classify job completed",
		"job", job.ID,
		"modelId", res.ModelID,
		"confidence", res.Confidence,
		"usedVision", res.UsedVision,
		"applied", res.Applied,
		"appliedTags", len(res.AppliedTags),
		"skippedReason", res.SkippedReason)
	return nil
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
	groups, err := tx.Identities().GroupsOfUser(ctx, p.UserID)
	if err != nil {
		return false, err
	}
	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		return false, err
	}
	// 同事务重读组成员，避免使用认证中间件阶段缓存的过期 p.Groups。
	p.Groups = groups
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
	groups, err := tx.Identities().GroupsOfUser(ctx, p.UserID)
	if err != nil {
		return false, err
	}
	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		return false, err
	}
	p.Groups = groups
	return c.eval.Check(ctx, tx, p, m, tags, nil).Allowed, nil
}

// planner 把 search.Parser/Codec 适配到 app.QueryPlanner。
type planner struct {
	parser *search.Parser
	codec  *search.Codec
}

func (p planner) Parse(raw string, f domain.Filters, limit int, opts ...domain.SearchOption) (domain.SearchSpec, error) {
	return p.parser.Parse(raw, f, limit, opts...)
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

// workerPath 解析 ysmcloset-worker 可执行文件：显式环境变量优先，其次同目录，最后 PATH。
//
// 找不到时返回空串：Registry 会在真正解码时报出可操作的错误（不会静默降级）。
func workerPath() string {
	if v := strings.TrimSpace(os.Getenv("YSMCLOSET_WORKER_PATH")); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	for _, candidate := range workerCandidates(filepath.Dir(exe)) {
		if st, statErr := os.Stat(candidate); statErr == nil && !st.IsDir() {
			return candidate
		}
	}
	if p, err := exec.LookPath("ysmcloset-worker"); err == nil {
		return p
	}
	return ""
}

// workerCandidates 返回同目录下 worker 的候选文件名（按优先级）。
//
// Windows 上可执行文件必须带 .exe：只 stat "ysmcloset-worker" 会永远失败，
// 表现为「服务能起、预览全部 404」，很难定位。这里两个名字都试。
func workerCandidates(dir string) []string {
	names := []string{"ysmcloset-worker", "ysmcloset-worker.exe"}
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// openStore 按 Options 选择并打开存储后端。
//
// 选择规则集中在这里，避免「每个调用点各判断一次」导致后端不一致。
func openStore(opts Options) (Store, error) {
	switch opts.Backend() {
	case BackendMariaDB:
		db, err := mariadb.Open(opts.DSN)
		if err != nil {
			return nil, fmt.Errorf("wire: open mariadb: %w", err)
		}
		// 物化组头（设计稿 §14.2）：默认开启；YSMCLOSET_GROUP_HEAD=0 退回现算收敛。
		db.SetGroupHead(GroupHeadEnabled())
		db.SetGroupHeadRatio(GroupHeadRatio())
		// 分面分批并行（YSMCLOSET_FACET_PARALLEL，默认 4）：写后重建的分面段是最大单项。
		db.SetFacetParallelism(FacetParallelism())
		return db, nil
	case BackendSQLite:
		db, err := sqlite.Open(opts.SQLitePath)
		if err != nil {
			return nil, fmt.Errorf("wire: open sqlite: %w", err)
		}
		// 与 MariaDB 同一条：默认用物化组头，YSMCLOSET_GROUP_HEAD=0 退回现算。
		db.SetGroupHead(GroupHeadEnabled())
		db.SetGroupHeadRatio(GroupHeadRatio())
		return db, nil
	default:
		return nil, errors.New("wire: 需要存储后端：设置 DSN（MariaDB）或 SQLitePath（SQLite 备选）")
	}
}

// filenameSyncAdapter 把 scanner 的文件名同步能力接到 app.FilenameSyncer 端口。
type filenameSyncAdapter struct{ inner *scanner.Scanner }

func (a filenameSyncAdapter) SyncRoot(ctx context.Context, rootID domain.RootID, apply bool) (domain.FilenameSyncReport, error) {
	return a.inner.SyncFilenames(ctx, rootID, apply)
}

func (a filenameSyncAdapter) SyncModel(ctx context.Context, modelID domain.ModelID) (domain.FilenameSyncEntry, error) {
	return a.inner.SyncModel(ctx, modelID)
}
