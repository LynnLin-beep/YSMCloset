// Package app 是应用用例层与组合根。
//
// 本文件定义组装所需的依赖与用例对象；端口契约见 ports.go，HTTP 契约见 service.go。
package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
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
	Parse(raw string, f domain.Filters, limit int) (domain.SearchSpec, error)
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

	// AllowPackageDownload 是原包下载的全局总开关（YMM_ALLOW_PACKAGE_DOWNLOAD）。
	//
	// 零值 false = 关闭，与设计稿 §6 的 fail-closed 口径一致：不配置就不提供下载。
	// 根级开关（roots.download_enabled）是全局之外的二次收紧，只能更严不能更松。
	AllowPackageDownload bool
	// PackageMaxBytes 是允许下载的源包上限（YMM_PACKAGE_MAX_BYTES，默认 512 MiB）。
	//
	// 目录先估算再打包，估算或文件大小超过此值返回 domain.ErrPayloadTooLarge（413），
	// 且在打开响应流之前失败——避免半截响应。
	PackageMaxBytes int64
}

// defaultPackageMaxBytes 是源包下载上限的默认值：512 MiB（设计稿 §6.5）。
//
// 取这么大是为了容下常见整合包（含贴图/音频），又不至于让单个请求长期占住连接。
const defaultPackageMaxBytes int64 = 512 << 20

// packageLimit 返回实际生效的源包上限。
//
// 未配置（0）或非法负值都回落到默认值：若直接把 0 当成上限，所有下载都会被判超限
// 并返回 413，等于"配错了就整体关闭"；负值同理。抽成方法是为了让回落逻辑可以脱离
// 存储/事务被直接测（config_test.go），不必为一条默认值断言搭假 Store。
func (c Config) packageLimit() int64 {
	if c.PackageMaxBytes <= 0 {
		return defaultPackageMaxBytes
	}
	return c.PackageMaxBytes
}

// DefaultConfig 返回首版默认参数。
func DefaultConfig() Config {
	return Config{
		SessionTTL:           12 * time.Hour,
		BulkTagLimit:         100,
		AllowPackageDownload: false,
		PackageMaxBytes:      defaultPackageMaxBytes,
	}
}

// Deps 是组装依赖。除 Preview/Scanner/Queue 与 Groups（版本组适配器补齐后才注入）可暂缺外，
// 其余为必需。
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
	if d.Config.SessionTTL == 0 {
		d.Config.SessionTTL = DefaultConfig().SessionTTL
	}
	if d.Config.BulkTagLimit == 0 {
		d.Config.BulkTagLimit = DefaultConfig().BulkTagLimit
	}
	// 无条件归一：0 与负值都回落到默认上限，避免"未配置"被当成上限 0（会把所有下载
	// 判成 413），也让后续读 cfg.PackageMaxBytes 的地方不必各自再判一次零值。
	d.Config.PackageMaxBytes = d.Config.packageLimit()
	if d.Logger == nil {
		d.Logger = slog.Default()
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
	}, nil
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
