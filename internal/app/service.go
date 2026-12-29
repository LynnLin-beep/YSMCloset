package app

import (
	"context"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Service 是 httpapi 依赖的唯一应用用例入口。
//
// 契约：
//   - 所有方法必须自行完成授权判定；httpapi 不做权限判断（设计稿 §4.2「服务器统一判定」）。
//   - 认证主体只来自入参 Principal（由认证中间件构造），不接受请求体声明的身份。
//   - 不可见资源返回 domain.ErrNotFound（对外统一 404），角色不足返回 domain.ErrForbidden（403）。
type Service interface {
	// ---- 认证 ----
	Login(ctx context.Context, username, password string) (*LoginResult, error)
	Logout(ctx context.Context, token string) error
	Account(ctx context.Context, p domain.Principal) (*Account, error)
	// Principal 由认证中间件调用：用明文令牌换取主体；令牌无效返回 domain.ErrUnauthorized。
	Principal(ctx context.Context, token string) (*domain.Principal, error)

	// ---- 库与检索 ----
	Search(ctx context.Context, p domain.Principal, req SearchRequest) (*SearchResult, error)
	Suggest(ctx context.Context, p domain.Principal, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error)
	ModelDetail(ctx context.Context, p domain.Principal, id domain.ModelID) (*domain.ModelDetail, error)
	// PatchModel 编辑普通字段；expectedRowVersion 来自 If-Match。
	PatchModel(ctx context.Context, p domain.Principal, id domain.ModelID, expectedRowVersion int64, patch PatchRequest) (*domain.ModelDetail, error)
	BulkTag(ctx context.Context, p domain.Principal, req BulkTagRequest) (*BulkTagResult, error)

	// ---- 版本列表与模型组（ADR 0003）----
	// Versions 返回同组内当前主体可见的版本（按版本号降序）；目标版本不可见 → 404。
	Versions(ctx context.Context, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error)
	// ListGroups 返回全部组（仅管理员：该视图不做可见性收敛）。
	ListGroups(ctx context.Context, p domain.Principal) ([]domain.ModelGroup, error)
	// MergeGroup / SplitGroup / RenameGroup 要求编辑者及以上；
	// 组不存在或对主体全不可见 → domain.ErrNotFound。
	MergeGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error
	SplitGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error
	RenameGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, title string) error
	// OpenPackage 返回该版本的原包字节流（受控：默认关闭，见设计稿 §6）。
	//
	// 契约：全部守卫（可见/发布状态/来源状态/全局开关/根开关/路径/大小）都在
	// **返回流之前**完成；返回非 nil error 时响应还没有开始写，handler 仍能给出
	// 正确的状态码。成功返回的流的 Close 会释放文件句柄并删除临时 zip。
	OpenPackage(ctx context.Context, p domain.Principal, modelID domain.ModelID) (*domain.PackageStream, error)

	// Preview 返回已审 IR 字节与资源索引；资源本身经 PreviewResource 单独取。
	Preview(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*PreviewBundle, error)
	PreviewResource(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, artifactID string, adminRoute bool) (*PreviewResource, error)

	// ---- 审核（管理面）----
	// Reviews 返回一页待审条目与**续页游标**（没有更多时为空串）。
	//
	// 游标必须真的回传：只接受不回传时，客户端永远只能拿第一页，积压超过一页后
	// 最早的待审条目会从界面上消失（看起来像"没人提交"）。
	Reviews(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.ReviewItem, string, error)
	DecideReview(ctx context.Context, p domain.Principal, rev domain.RevisionID, expectedVersion int64, decision ReviewDecision) (*domain.ReviewItem, error)

	// ---- 根目录与作业 ----
	CreateRoot(ctx context.Context, p domain.Principal, path, label string, trusted bool) (*domain.Root, error)
	// SetRootTrusted 变更根目录可信标记（管理员，写审计）。
	SetRootTrusted(ctx context.Context, p domain.Principal, rootID domain.RootID, trusted bool) error
	// SetRootDownloadEnabled 收紧/放开该根的原包下载（管理员，写审计）。
	//
	// 全局开关 Config.AllowPackageDownload 之外的第二道收紧：两处都允许才放行。
	SetRootDownloadEnabled(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error

	// ---- 文件名 ↔ 自定义标签同步（ADR 0002）----
	// SetRootFilenameTags 开启/关闭某根的文件名同步（会重命名用户文件，需管理员 + 审计）。
	SetRootFilenameTags(ctx context.Context, p domain.Principal, rootID domain.RootID, enabled bool) error
	// SyncFilenames 执行一次整根同步；apply=false 为预演。
	SyncFilenames(ctx context.Context, p domain.Principal, rootID domain.RootID, apply bool) (*domain.FilenameSyncReport, error)
	Roots(ctx context.Context, p domain.Principal) ([]domain.Root, error)
	RequestScan(ctx context.Context, p domain.Principal, rootID domain.RootID) (*ScanAccepted, error)
	Job(ctx context.Context, p domain.Principal, id domain.JobID) (*domain.JobView, error)
	// JobEvents 是 SSE 订阅：按模型可见性裁剪，会话或权限变化时关闭。
	JobEvents(ctx context.Context, p domain.Principal, id domain.JobID) (<-chan JobEvent, error)

	// ---- 账户、组、标签、策略、审计（管理面）----
	// Users 返回一页账户与**续页游标**（没有更多时为空串）。
	Users(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.User, string, error)
	CreateUser(ctx context.Context, p domain.Principal, req CreateUserRequest) (*domain.User, error)
	UpdateUser(ctx context.Context, p domain.Principal, id domain.UserID, req UpdateUserRequest) (*domain.User, error)
	Groups(ctx context.Context, p domain.Principal) ([]domain.Group, error)
	CreateGroup(ctx context.Context, p domain.Principal, name string) (*domain.Group, error)
	SetGroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID, userIDs []domain.UserID) error
	// GroupMembers 返回组成员 ID（管理员）。整体替换之前必须先看得到成员。
	GroupMembers(ctx context.Context, p domain.Principal, id domain.GroupID) ([]domain.UserID, error)

	Tags(ctx context.Context, p domain.Principal, typ *domain.TagType, after string, limit int) ([]domain.Tag, error)
	CreateTag(ctx context.Context, p domain.Principal, typ domain.TagType, name string) (*domain.Tag, error)
	RenameTag(ctx context.Context, p domain.Principal, id domain.TagID, name string) error
	MergeTags(ctx context.Context, p domain.Principal, from, into domain.TagID) error

	Policies(ctx context.Context, p domain.Principal) ([]domain.TagPolicy, error)
	// PolicyImpact 在改策略前展示受影响模型数（只统计调用方有权读取的部分）。
	PolicyImpact(ctx context.Context, p domain.Principal, tagID domain.TagID) (*PolicyImpact, error)
	// SetPolicy 整体替换受限标签的允许组。
	//
	// expectedVersion 来自 If-Match：nil = 没带（无条件覆盖），指向 0 = 认为策略还不存在，
	// 其余 = 期望的当前版本。条件不成立返回 domain.ErrPreconditionFailed（对外 412）。
	SetPolicy(ctx context.Context, p domain.Principal, tagID domain.TagID, groupIDs []domain.GroupID, expectedVersion *int64) error

	// Audit 返回一页审计事件与**续页游标**（没有更多时为空串）。
	//
	// 游标必须真的回传：只接受不回传时界面只能看第一页，超过一页之后更早的
	// `policy.set` / `source.rename` 永远翻不到，事后追责断链。
	Audit(ctx context.Context, p domain.Principal, f domain.AuditFilter) ([]domain.AuditEvent, string, error)

	// ---- 预览绑定（原包 ↔ 明文预览源）----
	CreateBinding(ctx context.Context, p domain.Principal, packageSourceID, plainSourceID domain.SourceID, packageVersion string) (*domain.PreviewBinding, error)
	Bindings(ctx context.Context, p domain.Principal) ([]domain.PreviewBinding, error)
	RevokeBinding(ctx context.Context, p domain.Principal, id string) error
}

// LoginResult 是登录成功的会话载荷。Token 只经 HttpOnly Cookie 下发。
type LoginResult struct {
	Token     string
	ExpiresAt time.Time
	Principal domain.Principal
}

// Account 是 GET /me 的返回：主体 + 角色 + 组 + 策略代次。
type Account struct {
	User        userView    `json:"user"`
	Groups      []groupView `json:"groups"`
	PolicyEpoch int64       `json:"policyEpoch"`
}

type userView struct {
	ID       domain.UserID `json:"id"`
	Username string        `json:"username"`
	Role     domain.Role   `json:"role"`
	Active   bool          `json:"active"`
}

type groupView struct {
	ID   domain.GroupID `json:"id"`
	Name string         `json:"name"`
}

// SearchRequest 是 GET /models 的已校验参数。
type SearchRequest struct {
	Query   string         `json:"q"`
	Filters domain.Filters `json:"filters"`
	Cursor  string         `json:"cursor"`
	Limit   int            `json:"limit"`
	// Ungrouped 对应查询参数 `grouped=false`（默认收敛，逐版本返回）。
	//
	// 字段名与 domain.SearchSpec.Ungrouped 同样取反向布尔：零值 = 收敛 = 默认行为，
	// 漏赋值的构造点不会静默退化成逐版本（那是 fail-open 方向）。
	// httpapi 只负责把 `grouped` 翻译成这个字段，收敛开关一律由 QueryPlanner.Parse
	// 写进 SearchSpec（解析产物唯一真相）。
	Ungrouped bool `json:"ungrouped"`
}

// SearchResult 是领域检索结果在用例层的别名。
//
// 它曾经多一个 `AppliedLimit`（"解析后的 limit 回显"），但 httpapi 组装响应时用的是
// 内嵌的 domain.SearchResult，那个字段**从来没有**被序列化过：契约（SearchPage）里没有
// `limit`，前端也从不读它。留着一个"看起来像契约、实际不在响应里"的字段，只会让下一个人
// 以为客户端拿得到解析后的 limit。要回显就正式改契约，不要留幽灵字段。
type SearchResult struct {
	domain.SearchResult
}

// PatchRequest 是可编辑普通字段；受控标签（限制标签、年龄分级）不在此处。
type PatchRequest struct {
	DisplayName *string        `json:"displayName,omitempty"`
	AddTags     []domain.TagID `json:"addTags,omitempty"`
	RemoveTags  []domain.TagID `json:"removeTags,omitempty"`
	// Notes 是版本备注（≤1000 字符，按 rune 计）。
	//
	// 指针三态与 domain.MetadataPatch.Notes 一致：nil = 不改动，空串 = 清空。
	Notes *string `json:"notes,omitempty"`
}

// BulkTagItem 是批量打标的单个对象，带各自版本以做原子并发控制。
type BulkTagItem struct {
	ModelID            domain.ModelID `json:"modelId"`
	ExpectedRowVersion int64          `json:"expectedRowVersion"`
}

// BulkTagRequest 是 POST /models/bulk-tag 的请求体。默认上限 100 条。
type BulkTagRequest struct {
	Items      []BulkTagItem  `json:"items"`
	AddTags    []domain.TagID `json:"addTags,omitempty"`
	RemoveTags []domain.TagID `json:"removeTags,omitempty"`
}

// BulkTagResult 是原子批次的结果；失败时整体不生效。
type BulkTagResult struct {
	Updated []BulkTagOutcome `json:"updated"`
}

// BulkTagOutcome 是单个对象的更新后版本。
type BulkTagOutcome struct {
	ModelID    domain.ModelID `json:"modelId"`
	RowVersion int64          `json:"rowVersion"`
}

// ReviewDecision 是管理员审核结论。Approve 时必须给出年龄分级。
type ReviewDecision struct {
	Approve bool   `json:"approve"`
	Reason  string `json:"reason,omitempty"`
	// RatingTagID 在 Approve 时必填：每个发布版本恰有一个年龄分级。
	RatingTagID *domain.TagID `json:"ratingTagId,omitempty"`
}

// PreviewBundle 是已审 IR 与资源清单。IR 不含物理路径。
type PreviewBundle struct {
	IR        []byte                   `json:"-"`
	Resources []domain.PreviewArtifact `json:"resources"`
}

// PreviewResource 是单个二进制资源。
type PreviewResource struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	// Open 返回资源内容；调用方负责关闭。
	Open func() ([]byte, error) `json:"-"`
}

// ScanAccepted 是 202 响应：返回作业 ID。
type ScanAccepted struct {
	JobID domain.JobID `json:"jobId"`
}

// JobEvent 是 SSE 事件载荷。
type JobEvent struct {
	JobID  domain.JobID    `json:"jobId"`
	State  domain.JobState `json:"state"`
	Detail string          `json:"detail,omitempty"`
}

// CreateUserRequest 是管理员创建账户的请求体。
type CreateUserRequest struct {
	Username string           `json:"username"`
	Password string           `json:"password"`
	Role     domain.Role      `json:"role"`
	Groups   []domain.GroupID `json:"groups,omitempty"`
}

// UpdateUserRequest 是账户更新的增量字段（带 row_version 做 412）。
type UpdateUserRequest struct {
	ExpectedRowVersion int64             `json:"expectedRowVersion"`
	Role               *domain.Role      `json:"role,omitempty"`
	Active             *bool             `json:"active,omitempty"`
	Password           *string           `json:"password,omitempty"`
	Groups             *[]domain.GroupID `json:"groups,omitempty"`
}

// PolicyImpact 是策略变更影响面。
type PolicyImpact struct {
	TagID         domain.TagID `json:"tagId"`
	AffectedCount int          `json:"affectedCount"`
	// VisibleToCaller 反映调用方自身可见集合，避免借管理面枚举隐藏资产。
	VisibleToCaller int `json:"visibleToCaller"`
}
