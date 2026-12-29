// Package app 是应用用例层与组合根。
//
// 本文件定义组装所需的依赖与用例对象；端口契约见 ports.go，HTTP 契约见 service.go。
package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// CatalogEditor 是目录用例端口（由 internal/catalog 实现）。
//
// 只声明用例层真正调用的方法，避免 app 直接依赖具体实现包。
type CatalogEditor interface {
	Patch(ctx context.Context, tx Tx, p domain.Principal, id domain.ModelID, expected int64, patch domain.MetadataPatch) (*domain.Model, error)
	Review(ctx context.Context, tx Tx, p domain.Principal, rev domain.RevisionID, expected int64, dec ReviewDecision) error
	BulkTag(ctx context.Context, tx Tx, p domain.Principal, req BulkTagRequest) (*BulkTagResult, error)
}

// Authorizer 是授权端口（由 internal/policy 实现）。
type Authorizer interface {
	// Resolve 返回可见集谓词；必须在调用方事务内使用。
	Resolve(ctx context.Context, tx Tx, p domain.Principal) (domain.VisibilityFilter, error)
	// Visible 做单条可见性判定（失败关闭）。
	Visible(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error)
	// Editable 判定主体能否编辑该模型的普通字段。
	Editable(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error)
	// VisibleForReview 判定主体能否经管理审核路由读取该模型的待审资产。
	// 语义：主体必须是管理员，且满足该模型全部受限标签的组要求（管理权不带来读取权）。
	VisibleForReview(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error)
}

// Authenticator 是身份端口（由 internal/identity 实现）。
type Authenticator interface {
	Authenticate(ctx context.Context, username, password string) (*LoginResult, error)
	Principal(ctx context.Context, token string) (*domain.Principal, error)
	Logout(ctx context.Context, token string) error
}

// QueryPlanner 是检索词法端口（由 internal/search 实现）。
type QueryPlanner interface {
	// Parse 把原始检索输入解析成 domain.SearchSpec。
	//
	// opts 是解析期的可选调整项（如 domain.WithUngrouped）：收敛开关必须在这里进入
	// spec，调用方不得解析后再改 spec（ADR 0003 §4：解析产物唯一真相）。
	Parse(raw string, f domain.Filters, limit int, opts ...domain.SearchOption) (domain.SearchSpec, error)
	Encode(pos domain.CursorPosition) string
	Decode(s string) (domain.CursorPosition, error)
	Validate(pos domain.CursorPosition, hash string, p domain.Principal, policyEpoch, catalogEpoch int64) error
	FilterHash(f domain.Filters, rawQuery string) string
}

// Scanner 是对账端口（由 internal/scanner 实现）。
type Scanner interface {
	Reconcile(ctx context.Context, rootID domain.RootID) (domain.ScanReport, error)
}

// JobQueue 是作业队列端口（由 internal/jobs 实现）。
type JobQueue interface {
	Enqueue(ctx context.Context, j domain.Job) (domain.JobID, bool, error)
	// EnqueueTx 在调用方事务内入队：app 用例本身已开启事务，
	// 再调 Enqueue 会嵌套事务（SQLite 单写者下直接报错）。
	EnqueueTx(ctx context.Context, tx Tx, j domain.Job) (domain.JobID, bool, error)
}

// PreviewStore 是已发布预览资源的读取端口（由 internal/preview 实现）。
type PreviewStore interface {
	// IR 返回已登记 IR 字节；未登记返回 domain.ErrNotFound。
	IR(ctx context.Context, tx Tx, rev domain.RevisionID) ([]byte, error)
	// Resource 返回单个已登记资源。
	Resource(ctx context.Context, tx Tx, rev domain.RevisionID, artifactID domain.ArtifactID) (mediaType string, data []byte, err error)
}

// Config 是用例层可调参数。零值不安全的地方显式给出默认值。
type Config struct {
	// SessionTTL 是会话有效期。
	SessionTTL time.Duration
	// BulkTagLimit 是批量打标单批上限（设计稿 §7.2：默认 100）。
	BulkTagLimit int
	// RateLimits 等由 httpapi 负责；此处只保留用例相关参数。

	// AllowPackageDownload 是原包下载的全局总开关（YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD）。
	//
	// 零值 false = 关闭，与设计稿 §6 的 fail-closed 口径一致：不配置就不提供下载。
	// 根级开关（roots.download_enabled）是全局之外的二次收紧，只能更严不能更松。
	AllowPackageDownload bool
	// PackageMaxBytes 是允许下载的源包上限（YSMCLOSET_PACKAGE_MAX_BYTES，默认 512 MiB）。
	//
	// 目录先估算再打包，估算或文件大小超过此值返回 domain.ErrPayloadTooLarge（413），
	// 且在打开响应流之前失败——避免半截响应。
	PackageMaxBytes int64
	// PackageTempDir 是目录包现场打 zip 的落脚目录（设计稿 §6 的 <data-dir>/tmp）。
	//
	// 为什么必须可配而不是直接用 os.TempDir()：生产上 /tmp 常是 tmpfs，
	// 一个 512 MiB 的包会直接把内存挤爆；组合根因此传 <data-dir>/tmp。
	// 空串回落系统临时目录，只为让未走 wire 的嵌入方/测试仍能工作。
	PackageTempDir string

	// CacheDisabled 关闭检索的「分面 + 总数」缓存（设计稿 §10，`YSMCLOSET_CACHE_DISABLED`）。
	//
	// 为什么存**反向**布尔而不是 CacheEnabled bool：缓存的默认值是**开启**，而布尔
	// 零值是 false。若字段正向，`Config{}`（忘了配、新加的构造点、嵌入方的最小配置）
	// 会被读成"显式关闭"，于是"忘了配"与"刻意关掉"再也分不清，默认值只能靠每个
	// 构造点各自记得填 true——这正是本文件其它默认值被抽进 normalized() 的理由。
	// 反向布尔的零值就是期望的默认行为，与 domain.SearchSpec.Ungrouped 同一取舍。
	// 对外的正向语义由 Config.CacheEnabled() 给出（名字与设计稿一致）。
	CacheDisabled bool
	// CacheTTL 是分面/总数快照的有效期（默认 30 s，§10.3 的兜底失效）。
	CacheTTL time.Duration
	// CacheSize 是 LRU 条数上限（默认 512）。
	CacheSize int
	// CacheMaxBytes 是 LRU 字节预算（默认 32 MiB）。
	CacheMaxBytes int64

	// IdSnapshotSize / IdSnapshotMaxBytes 是**代表 id 快照**（设计稿 §11）的容量，
	// 与上面三个分面/总数参数**相互独立**（§11.1 要求单列：8 份 / 32 MiB）。
	//
	// 为什么必须分开：两份缓存的大小差两个数量级——分面每份几 KB，25k 组的 id 快照
	// 约 1.3 MiB。共用一份预算时，要么把分面挤出缓存（它们的键更碎、命中率更高），
	// 要么让 id 快照永远超预算。分开之后各自的 LRU 只会淘汰自己，退路也各自独立
	// （快照被淘汰 → 退回 §10 的只查列表路径，见 searchcache.go）。
	IdSnapshotSize int
	// IdSnapshotMaxBytes 同时兼作"快照查询的硬上限"（按每条 id 的固定开销换算成条数）：
	// 装不下的库不缓存快照，而不是缓存半份（半份会让 TotalEstimate 变成截断值）。
	IdSnapshotMaxBytes int64

	// CacheSWRDisabled 关闭 stale-while-revalidate（设计稿 §12，`YSMCLOSET_CACHE_SWR=0`）。
	//
	// 同样是**反向**布尔：SWR 的默认值是开启（TTL 到期先返回旧快照、重建挪到后台），
	// 而布尔零值是 false。若正向存 CacheSWR bool，`Config{}`（忘了配的构造点、嵌入方
	// 的最小配置）会被读成"显式关闭"，默认值就只能靠每个构造点各自记得填 true——
	// 与 CacheDisabled 完全同一条裁决。对外的正向语义由 Config.SWREnabled() 给出。
	//
	// 关掉它的效果是**退回 §10/§11 的时间语义**：TTL 一到就同步重建（老行为），
	// 而不是"缓存变小"或"结果不同"——SWR 只影响延迟与数字的瞬时新旧。
	CacheSWRDisabled bool
	// StaleMaxFactor 是**陈旧上限**的倍数：同键条目最多陈旧 TTL×factor（默认 5，
	// 即 30 s TTL 下最多 150 s），超过就强制同步重建（§12.1）。
	//
	// 为什么要有上限：后台连续失败（DB 抖动、磁盘满）时，"一直返回旧数字"必须有个头，
	// 否则一次持续的故障会让浏览页永远停在某个快照上，且没有任何迹象。
	// <=0 回落默认值：0 会让上限等于 0（等于把 SWR 静默关掉），负值同理。
	StaleMaxFactor int

	// GroupHeadDisabled 关闭「物化组头」读路径（设计稿 §14.2，`YSMCLOSET_GROUP_HEAD=0`）。
	//
	// 反向布尔（与 CacheDisabled / CacheSWRDisabled 同一裁决）：物化是默认，零值 = 用物化；
	// 任何忘记赋值的构造点（测试、嵌入方、新加的装配）都退回生产默认，而不是静默换口径。
	// 关掉它的效果是**退回现算收敛**（collapsedGroupsSQL）：结果逐字段相同（§14.2 的正确性
	// 不变量），只是把 §14 省下的那部分代价付回去——这是排障与对照测试的开关，不是常规配置。
	//
	// 真正的切换点在适配器上（persistence 包的 SetGroupHead：收敛发生在 SQL 里，形态由
	// 适配器决定）；本字段是"生效配置"在 app 层的单一投影，供 doctor 与启动日志展示。
	GroupHeadDisabled bool

	// GroupHeadRatio 是"需要补正的组占总组数"的比例阈值（`YSMCLOSET_GROUP_HEAD_RATIO`，默认 50）。
	//
	// 语义：H 超过它就把整条请求退回现算（collapsedGroupsSQL，结果相同、代价同改动前）。
	// 它是**性能开关**而不是正确性开关：值只影响"这条请求走哪条路"，不影响结果。
	// 0/负值回落 DefaultGroupHeadRatio（配错不该等于"永不物化"）。
	// 真正的消费点是适配器（DB.SetGroupHeadRatio），本字段是生效值在 app 层的投影，供 doctor 展示。
	GroupHeadRatio int
}

// CacheEnabled 报告检索缓存是否生效（默认生效，见 Config.CacheDisabled 的说明）。
//
// 单独给一个方法而不是让调用方写 `!cfg.CacheDisabled`：正向语义只在这里出现一次，
// 免得每个读配置的地方各写一遍取反（漏一个就变成"配置反着理解"）。
func (c Config) CacheEnabled() bool { return !c.CacheDisabled }

// GroupHeadEnabled 报告物化组头读路径是否生效（默认生效，见 Config.GroupHeadDisabled）。
//
// 与 CacheEnabled 同一条理由：正向语义只出现一次，免得每个读配置的地方各写一遍取反。
func (c Config) GroupHeadEnabled() bool { return !c.GroupHeadDisabled }

// SWREnabled 报告 stale-while-revalidate 是否生效（默认生效，见 Config.CacheSWRDisabled）。
//
// 与 CacheEnabled 同一条理由：正向语义只出现一次，免得每个读配置的地方各写一遍取反。
// 注意它**不隐含** CacheEnabled：缓存整体关闭时 SWR 无从谈起，调用点必须先确认有缓存
// （App 侧用 a.flight == nil 表达那件事）。
func (c Config) SWREnabled() bool { return !c.CacheSWRDisabled }

// DefaultGroupHeadRatio 是"需要补正的组占总组数"的比例阈值默认值（`YSMCLOSET_GROUP_HEAD_RATIO`）。
//
// 取 4096 的实测理由见 persistence 侧 defaultGroupHeadCorrectionLimit 的注释：512 在
// 50k×2 + 3% 受限数据上（736 个被挡头）会把**每条**请求都推回现算。
const DefaultGroupHeadRatio = 50

// defaultStaleMaxFactor 是陈旧上限的默认倍数（设计稿 §12.1：TTL×5）。
//
// 取 5（默认 TTL 30 s → 最多陈旧 150 s）的理由：既能让周期性的 TTL 尖峰全部消失
// （后台刷新有 5 个 TTL 的时间窗去成功），又给"后台连续失败"留了一个明确的、可解释的
// 上界——超过它浏览页必须回到真实数据，而不是无限期停留在旧快照。
const defaultStaleMaxFactor = 5

// defaultPackageMaxBytes 是源包下载上限的默认值：512 MiB（设计稿 §6，`YSMCLOSET_PACKAGE_MAX_BYTES`）。
//
// 取这么大是为了容下常见整合包（含贴图/音频），又不至于让单个请求长期占住连接。
const defaultPackageMaxBytes int64 = 512 << 20

// normalized 补齐零值不安全的字段，返回可直接使用的配置。
//
// 为什么单独成方法：`New()` 里随手写 `if x == 0 { x = default }` 无法被测试直接覆盖
// （要断言就得搭一整套假 Store/Authenticator/Catalog/Planner/Hasher），于是默认值
// 长期无人守护。抽成纯函数后 config_test.go 可以直接断言每个回落分支。
func (c Config) normalized() Config {
	if c.SessionTTL <= 0 {
		c.SessionTTL = 12 * time.Hour
	}
	if c.BulkTagLimit <= 0 {
		c.BulkTagLimit = 100
	}
	// 0 与非法负值都回落到默认上限：若把 0 当成上限，所有下载都会被判超限并返回
	// 413，等于"配错了就整体关闭下载"；负值同理。
	if c.PackageMaxBytes <= 0 {
		c.PackageMaxBytes = defaultPackageMaxBytes
	}
	// AllowPackageDownload 不做归一：零值 false 就是"关闭"，正是期望的 fail-closed 语义。
	//
	// 检索缓存的三支同理（<=0 一律回落）：TTL<=0 会让缓存"立刻过期"（等于每请求回源，
	// 白付锁与哈希）；CacheSize<=0 会让 LRU 一条都不存；CacheMaxBytes<=0 会让所有快照
	// 被判超预算。三者都是"配错就静默退化成关闭"，必须回落到默认值。
	// CacheDisabled 不做归一：零值 false = 开着，正是期望的默认行为。
	if c.CacheTTL <= 0 {
		c.CacheTTL = defaultCacheTTL
	}
	if c.CacheSize <= 0 {
		c.CacheSize = defaultCacheEntries
	}
	if c.CacheMaxBytes <= 0 {
		c.CacheMaxBytes = defaultCacheMaxBytes
	}
	// 代表 id 快照的两支同理（§11.1）：<=0 一律回落。
	// 0 当成上限会让"一条都存不下 / 一次都不存"，等于把 §11 静默关掉，
	// 而 §11 的收益（340 ms → 50 ms）本就只在配置正确时才存在。
	if c.IdSnapshotSize <= 0 {
		c.IdSnapshotSize = defaultIDSnapshotEntries
	}
	if c.IdSnapshotMaxBytes <= 0 {
		c.IdSnapshotMaxBytes = defaultIDSnapshotMaxBytes
	}
	// 回退集上限同理：0/负值回落默认值（否则等于"永不物化"，且不会有任何报错）。
	if c.GroupHeadRatio <= 0 {
		c.GroupHeadRatio = DefaultGroupHeadRatio
	}
	// SWR 的陈旧上限倍数（§12.1）<=0 一律回落：
	//   - 0 会让上限变成"恰好 TTL"，等于把 SWR 静默降级成"TTL 到期即重建"（老行为）；
	//   - 负值让上限为负，条目一写进去就"超过上限"，比关掉还糟（每次请求都同步重建，
	//     却还要付一次后台判定的代价）。
	// CacheSWRDisabled 不做归一：零值 false = 开着，正是期望的默认行为。
	if c.StaleMaxFactor <= 0 {
		c.StaleMaxFactor = defaultStaleMaxFactor
	}
	return c
}

// DefaultConfig 返回首版默认参数。
//
// 直接复用 normalized()：默认值只写一遍，避免"构造函数填一套、归一函数填另一套"后
// 两条路径悄悄分叉（例如 PackageMaxBytes 在 DefaultConfig 是 512 MiB，归一却是 256 MiB）。
func DefaultConfig() Config { return Config{}.normalized() }

// Deps 是组装依赖。契约（与 New 的行为一一对应）：
//
//   - 必需（New 校验非 nil，缺失立刻返回错误）：Store、Auth、Authorizer、Catalog、
//     Planner、Hasher。
//   - 有默认值（nil 时自动补齐，不报错）：Clock→SystemClock、IDs→RandomIDGen、
//     Logger→slog.Default、Config→normalized()。
//   - 可选（New 不校验，缺失时相关用例返回 domain.ErrUnsupported 而不是 panic）：
//     Bindings、FilenameSync、Queue，以及版本组适配器补齐前的 Groups。
//   - Preview 由预览用例直接调用（internal/app/preview.go 不判空），nil 会 panic，
//     组合根必须注入；Scanner 目前只被保存、app 内尚未使用。
type Deps struct {
	Store        Store
	Clock        Clock
	IDs          IDGen
	Auth         Authenticator
	Authorizer   Authorizer
	Catalog      CatalogEditor
	Planner      QueryPlanner
	Hasher       PasswordHasher
	Bindings     BindingRepo
	Groups       GroupRepo // 模型组仓储：由适配器直接提供（不在 Tx 内）；适配器补齐前为 nil
	FilenameSync FilenameSyncer
	Preview      PreviewStore
	Scanner      Scanner
	Queue        JobQueue
	Config       Config
	Logger       *slog.Logger
}

// App 实现 Service。所有用例自行完成授权判定（设计稿 §4.2）。
type App struct {
	store        Store
	clock        Clock
	ids          IDGen
	auth         Authenticator
	authorizer   Authorizer
	catalog      CatalogEditor
	planner      QueryPlanner
	bindings     BindingRepo
	groups       GroupRepo
	filenameSync FilenameSyncer
	hasher       PasswordHasher
	preview      PreviewStore
	scanner      Scanner
	queue        JobQueue
	cfg          Config
	log          *slog.Logger
	// cache 是分面/总数缓存（设计稿 §10）；按配置为 nil 时整条缓存路径关闭。
	cache *searchCache
	// snapshots 是代表 id 快照（设计稿 §11）：容量与上面那份缓存独立（§11.1）。
	snapshots *idCache
	// flight 是同键回源的单飞登记：一次回源同时构建两份缓存，所以单飞也必须是同一份。
	flight *searchFlight
	// swrRefreshing 数在飞的后台刷新（§12.2）。
	//
	// 它只有两个用途：测试要能**确定性地**等"后台刷新完成"（而不是 sleep），
	// 以及把"后台 goroutine 的生命周期"写在一处——Add 只由发起刷新的一侧调用，
	// Done 在 goroutine 退出时调用，因此 Wait 返回就意味着所有后台刷新都已结束。
	// 生产路径不调用 Wait：App 没有 Close 钩子，后台刷新的上界由 swrRefreshTimeout
	// 保证（见 refreshInBackground 的注释）。
	swrRefreshing sync.WaitGroup
}

// 编译期断言：App 必须实现 Service。
var _ Service = (*App)(nil)

// New 组装用例层。缺少必需依赖时立即失败，避免运行期 nil panic。
func New(d Deps) (*App, error) {
	if d.Store == nil {
		return nil, errors.New("app: Store is required")
	}
	if d.Clock == nil {
		d.Clock = SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = RandomIDGen{}
	}
	if d.Auth == nil {
		return nil, errors.New("app: Authenticator is required")
	}
	if d.Authorizer == nil {
		return nil, errors.New("app: Authorizer is required")
	}
	if d.Catalog == nil {
		return nil, errors.New("app: CatalogEditor is required")
	}
	if d.Planner == nil {
		return nil, errors.New("app: QueryPlanner is required")
	}
	if d.Hasher == nil {
		return nil, errors.New("app: PasswordHasher is required")
	}
	// 配置归一交给 normalized()：默认值只有一处定义，也可被 config_test.go 直接断言。
	d.Config = d.Config.normalized()
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	// 缓存默认开启（见 Config.CacheDisabled 的反向布尔取舍）；关掉时整条路径不存在，
	// 而不是"存在但不用"——nil 缓存让读路径只有一条（全量查询），不留双分支。
	var (
		cache  *searchCache
		snaps  *idCache
		flight *searchFlight
	)
	if d.Config.CacheEnabled() {
		cache = newSearchCache(d.Config)
		snaps = newIDCache(d.Config)
		flight = newSearchFlight()
	}
	return &App{
		store:        d.Store,
		clock:        d.Clock,
		ids:          d.IDs,
		auth:         d.Auth,
		authorizer:   d.Authorizer,
		catalog:      d.Catalog,
		planner:      d.Planner,
		bindings:     d.Bindings,
		groups:       d.Groups,
		filenameSync: d.FilenameSync,
		hasher:       d.Hasher,
		preview:      d.Preview,
		scanner:      d.Scanner,
		queue:        d.Queue,
		cfg:          d.Config,
		log:          d.Logger,
		cache:        cache,
		snapshots:    snaps,
		flight:       flight,
	}, nil
}

// CacheStats 返回分面/总数缓存的累计计数：hits / misses / evictions / 占用字节。
//
// 为什么需要它（设计稿 §10.6 的可观测项）：缓存的收益完全体现在"命中率"上，
// 而命中率在功能上**不可见**——命中与未命中返回同一份 JSON。没有这两个数字，
// "缓存到底有没有生效"只能靠猜；`ysmcloset doctor` 与 serve 启动日志各打一行。
//
// 缓存被关闭时返回全零（不是错误）：调用方（doctor）不该为一个可选加速手段报错。
func (a *App) CacheStats() (hits, misses, evictions, bytes int64) {
	if a.cache == nil {
		return 0, 0, 0, 0
	}
	return a.cache.stats()
}

// SnapshotStats 返回**代表 id 快照**缓存（设计稿 §11）的累计计数与占用字节。
//
// 与 CacheStats 分开而不是相加：两份缓存的键相同但容量独立（§11.1），
// 相加会把"快照被淘汰但聚合还在"这种关键状态抹平——而那正是"命中率虚高、
// 实际每次都退回只查列表"的征兆。bench（tests/perf）与后续的可观测项按需各取一条。
func (a *App) SnapshotStats() (hits, misses, evictions, bytes int64) {
	if a.snapshots == nil {
		return 0, 0, 0, 0
	}
	return a.snapshots.stats()
}

// SWRStats 是 stale-while-revalidate 的累计计数（设计稿 §12.3）。
//
// 为什么用结构体而不是更长的一串返回值：这些数字是运维/bench 读的**报表**，
// 加一维不该让所有调用点重排列解构；而 `CacheSWRStats()` 那 3 元组被 bench
// （tests/perf）与验收用例解构使用（不在本轮的写作用域），保留成兼容视图。
type SWRStats struct {
	// StaleServed 是用陈旧快照出页的响应数（§12.3）。
	StaleServed int64
	// Refreshes 是真正起来的后台重建次数。按条目代际去重：同一代际至多一次（§12.2）。
	Refreshes int64
	// FacetRefreshes / SnapshotRefreshes 按**触发方**拆分 Refreshes，
	// 恒有 FacetRefreshes+SnapshotRefreshes == Refreshes。
	//
	// 用途：一次到期到底产生 1 次还是 2 次后台重建，是 SWR 唯一容易做错的计数口径
	// （分面缓存与 id 快照是两份独立 LRU，各自都能判过期）。合并刷新把两份一起重建，
	// 所以常态是"1 次到期 → 1 次重建，触发方是分面"；SnapshotRefreshes 只在
	// "分面新鲜、快照过期"的失配窗口出现。
	FacetRefreshes    int64
	SnapshotRefreshes int64
	// Errors 是后台重建失败次数（含 panic 被兜住的那一类）。
	Errors int64
}

// SWRStats 返回 stale-while-revalidate 的完整累计计数（含按触发方拆分的维度）。
func (a *App) SWRStats() SWRStats {
	if a.flight == nil {
		return SWRStats{}
	}
	c := a.flight.swrStats()
	return SWRStats{
		StaleServed:       c.staleServed,
		Refreshes:         c.refreshes,
		FacetRefreshes:    c.facetRefreshes,
		SnapshotRefreshes: c.snapshotRefreshes,
		Errors:            c.errors,
	}
}

// CacheSWRStats 返回 stale-while-revalidate（设计稿 §12.3）的 3 元组视图。
//
// 为什么保留这个形状：`tests/perf/apprunner.go`（bench 的 `-via-app` 上报）与
// `cmd/ysmcloset-bench` 解构的是三个返回值，而它们在写作用域之外；改成结构体会让那边编译失败。
// 新代码请用 SWRStats()（多一个"按触发方拆分"的维度）。
//
// 缓存关闭时返回全零（不是错误）：与 CacheStats 同一条裁决——可选的加速手段不该让
// 调用方（doctor / 监控）为一个"没开"的功能报错。
func (a *App) CacheSWRStats() (staleServed, backgroundRefreshes, backgroundErrors int64) {
	if a.flight == nil {
		return 0, 0, 0
	}
	c := a.flight.swrStats()
	return c.staleServed, c.refreshes, c.errors
}

// Clock 暴露注入时钟供测试断言。
func (a *App) Clock() Clock { return a.clock }

// audit 在事务内追加审计。审计失败不静默：返回错误使整笔事务回滚。
func (a *App) audit(ctx context.Context, tx Tx, p domain.Principal, action, objectType, objectID, detail string) error {
	return tx.Audit().Append(ctx, domain.AuditEvent{
		ID:          domain.AuditEventID(a.ids.NewID(PrefixAudit)),
		ActorUserID: p.UserID,
		Action:      action,
		ObjectType:  objectType,
		ObjectID:    objectID,
		Detail:      detail,
		At:          domain.Time(a.clock.Now()),
	})
}

// FilenameSyncer 是「文件名 ↔ 自定义标签」同步端口（由 internal/scanner 实现）。
//
// 放在 app 侧是为了让用例层可以：
//   - 提供管理员触发的整根同步（SyncRoot）；
//   - 在标签变更后自动重命名该模型的源文件（SyncModel）。
type FilenameSyncer interface {
	SyncRoot(ctx context.Context, rootID domain.RootID, apply bool) (domain.FilenameSyncReport, error)
	SyncModel(ctx context.Context, modelID domain.ModelID) (domain.FilenameSyncEntry, error)
}
