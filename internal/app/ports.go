// Package app 是应用用例层与组合根：事务边界、事件、适配器编排。
//
// 本文件是**冻结的持久层端口契约**。所有适配器（internal/persistence/sqlite 等）
// 通过 Go 隐式接口实现这些方法集；httpapi / catalog / scanner / preview 只依赖这里。
// 修改任何方法签名都必须同步该适配器与其测试，并在提交信息中注明 "contract:"。
package app

import (
	"context"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Store 是持久化入口：提供事务与只读快照。
type Store interface {
	// WithTx 在单个事务中执行 fn。fn 返回错误则回滚。
	//
	// 回调必须可安全重跑：实现**可能**在死锁/锁等待超时时把整个 fn 在**事务边界**
	// 重跑（MariaDB 适配器就是这样，见其 WithTx 注释；SQLite 单写者不重试）。因此
	// fn 里只能有数据库操作或幂等的外部读，不要放不可撤销的外部副作用
	// （改名、发消息、扣款）——重跑会把副作用再做一遍。事务内的审计/游标代次随事务
	// 一起回滚，天然可重跑。
	WithTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	// Close 释放底层资源。
	Close() error
}

// Tx 是一次事务（或只读快照）内可见的仓储集合。
//
// 约束：同一 Tx 内的读判定与写必须共用同一快照，避免先判定后跨事务泄漏
// （设计稿 §10 权限验证项）。
type Tx interface {
	Identities() IdentityRepo
	Sessions() SessionRepo
	Models() ModelRepo
	// Groups 是模型组仓储（同模型多版本，ADR 0003）。
	//
	// 与 Deps.Groups 是同一个端口的两个访问点：事务内（ingest 写归属时）走这里，
	// 独立于目录事务的批量/管理操作由组合根注入。组操作不参与可见性判定。
	Groups() GroupRepo
	Revisions() RevisionRepo
	Tags() TagRepo
	Policies() PolicyRepo
	Roots() RootRepo
	Sources() SourceRepo
	Jobs() JobRepo
	Artifacts() ArtifactRepo
	Audit() AuditRepo
	Settings() SettingsRepo
}

// IdentityRepo 是用户、组与成员关系。
type IdentityRepo interface {
	UserByID(ctx context.Context, id domain.UserID) (*domain.User, error)
	UserByUsername(ctx context.Context, username string) (*domain.User, error)
	CreateUser(ctx context.Context, u domain.User) error
	// UpdateUserRole 以 row_version 做乐观并发控制，返回新版本号。
	UpdateUserRole(ctx context.Context, id domain.UserID, role domain.Role, expectedRowVersion int64, now time.Time) (int64, error)
	// UpdateUserActive 启用/禁用账户，返回新版本号。
	UpdateUserActive(ctx context.Context, id domain.UserID, active bool, expectedRowVersion int64, now time.Time) (int64, error)
	UpdateUserPassword(ctx context.Context, id domain.UserID, passwordHash string, now time.Time) error
	ListUsers(ctx context.Context, afterID domain.UserID, limit int) ([]domain.User, error)

	GroupByID(ctx context.Context, id domain.GroupID) (*domain.Group, error)
	GroupByName(ctx context.Context, name string) (*domain.Group, error)
	CreateGroup(ctx context.Context, g domain.Group) error
	ListGroups(ctx context.Context, limit int) ([]domain.Group, error)
	GroupsOfUser(ctx context.Context, userID domain.UserID) ([]domain.GroupID, error)
	MembersOfGroup(ctx context.Context, groupID domain.GroupID) ([]domain.UserID, error)
	AddMember(ctx context.Context, groupID domain.GroupID, userID domain.UserID) error
	RemoveMember(ctx context.Context, groupID domain.GroupID, userID domain.UserID) error
}

// SessionRepo 只持有令牌摘要。
type SessionRepo interface {
	Create(ctx context.Context, s domain.Session) error
	ByTokenHash(ctx context.Context, tokenHash []byte) (*domain.Session, error)
	Touch(ctx context.Context, tokenHash []byte, at time.Time) error
	Delete(ctx context.Context, tokenHash []byte) error
	DeleteExpired(ctx context.Context, now time.Time) (int64, error)
	DeleteByUser(ctx context.Context, userID domain.UserID) (int64, error)
}

// ModelRepo 覆盖目录、检索与分面。可见性 SQL 的唯一实现点在此适配器内
// （见 sqlite/visibility.go），上层不得自行拼装可见性条件。
type ModelRepo interface {
	Get(ctx context.Context, id domain.ModelID) (*domain.Model, error)
	// BySource 按来源查找模型；未登记返回 domain.ErrNotFound。
	BySource(ctx context.Context, sourceID domain.SourceID) (*domain.Model, error)
	// Create 建立模型；若同一 source 已有模型则返回已有的 ID 且 created=false。
	Create(ctx context.Context, m domain.Model) (created bool, err error)
	// SearchVisible 返回当前可见集合内的一页结果，并计算分面。
	SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error)
	// ListRepresentativeIDs 返回可见集内**整份**有序代表 id 列表（代表 id 快照的构建入口，
	// 设计稿 §11.2）。
	//
	// 契约：
	//   - ids[k] 是排序 (updated_at DESC, id ASC) 上的第 k 行——收敛模式下是每组的代表
	//     版本，spec.Ungrouped 时为逐版本（一行一个版本）；
	//   - versionCounts[k] 是 ids[k] 那条代表版本的**可见**版本数（ACL 先于计数：
	//     被挡掉的版本不计数；逐版本模式恒为 1），与 SearchVisible 的 Items[].VersionCount 同口径；
	//   - updatedAtMicro[k] 是 ids[k] 的排序键（Unix 微秒），用于游标在快照里的定位；
	//   - 与 SearchVisible 的 Items 必须**逐条同序**（适配器层有同数据集对照用例）。
	//
	// **忽略 spec.After**：快照是"整份列表"，分页由调用方按下标切；带游标只拿到半截，
	// 会让深翻页定位到错误下标。SkipFacets/SkipTotal 同样与它无关（它不算分面也不数总数）。
	//
	// limit <= 0 表示不限；> 0 是调用方按内存预算给出的硬上限。**返回条数 == limit 时
	// 调用方不得把结果当作完整快照**（可能被截断），必须放弃缓存、走 SearchVisible。
	ListRepresentativeIDs(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, limit int) (ids []domain.ModelID, versionCounts []int32, updatedAtMicro []int64, err error)
	// ByIDs 按 id 批量取回**当前可见**的整行摘要（快照命中路径的回表步骤，设计稿 §11.2 第 3 步）。
	// 纵深防御：即使调用方手里的 id 来自一份过期快照，这里也必须带完整可见性谓词；
	// 不可见/已删除的 id 直接缺席（不报错），调用方据"取回条数 < 请求条数"判定快照失效。
	// 返回顺序不作保证（调用方按快照顺序重排）。
	//
	// VersionCount 不在这里计算：它是"组口径"，需要另一次聚合（等于 ListRepresentativeIDs
	// 的 versionCounts），因此留 0；快照命中路径必须用快照里的 counts 覆盖它。
	ByIDs(ctx context.Context, vis domain.VisibilityFilter, ids []domain.ModelID) ([]domain.ModelSummary, error)
	// FacetsVisible 只计算可见集内的**五个分面**（不取列表、不数总数）。
	//
	// 为什么单独成为一条端口：代表 id 快照的未命中路径（设计稿 §11.2 的快照构建）已经拿到了
	// 整份有序 id 与每行可见版本数，列表与总数都由快照给出；它唯一还需要持久层额外算的聚合
	// 就是分面。若让它继续调 SearchVisible，就会把"收敛 + 排序 + 回表"再付一遍
	// （round18 实测 50k 上多付 192 ms），这正是 §11 要消掉的重复。
	//
	// 口径必须与 SearchVisible 返回的 Facets **逐字段相等**：同一份可见集（含"库里没有组
	// 就跳过收敛"的探测）、同一套分面忽略自身筛选的规则。适配器层有同数据集对照用例。
	FacetsVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (domain.Facets, error)
	// FacetCountsForModels 在**数据库里**聚合这一批模型的标签计数（设计稿 §13.2 第 2/3 步）：
	//
	//	SELECT t.type, t.id, t.name, COUNT(*)
	//	  FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
	//	 WHERE mt.model_id IN (<这一批>)
	//	 GROUP BY t.id, t.type, t.name
	//
	// 为什么是"计数"而不是"每个模型的标签列表"（Fix round 1 的裁决）：把 12.5 万行关联
	// 搬回 Go 要 ~28 MB 分配 / 每次重建（每行 ~1.3 µs），而分面只是计数——聚合下推后每批
	// 只回几百行（按标签数，不按关联数），Go 侧只剩"跨批相加 + 排序 + 截断"。
	//
	// 契约（2026-11-30 修订：分批下沉到实现，见下）：
	//   - 粒度 (tag_id, type, name)：一个标签一条，Count = **全部传入 id** 里挂着它的个数
	//     （model_tags 主键 (model_id, tag_id) 保证同一 id 同一标签只算一次）；
	//   - **不做截断**：每类型上限由调用方在拿到完整计数之后施加（domain.FacetLimit）；
	//   - **不做可见性过滤**：id 由调用方给（已来自 ListRepresentativeIDs 的可见代表集）。
	//     可见性判定只发生在"哪些 id 进来"这一步，两条分面路径因此不可能分叉；
	//   - 顺序不作保证（调用方合并后自己排序：count DESC, name ASC）；
	//   - 空 ids 不发查询，返回空结果（空快照的重建因此零 SQL）；
	//   - **调用方传整份 id，不要自己切批**：实现负责切批、跨批相加与去重。切批下沉是
	//     为了让它能并行（50k×2 实测分面段 267 → 84 ms）——每次 IN 都是一次覆盖索引
	//     点查，批之间无依赖，串行等于把核晾着；
	//   - **实现可以在独立连接上并行分批，因此不与调用方事务同一 MVCC 快照**（读路径
	//     实测如此）。这不改变可见性：计数只针对传入的 id，快照差异最多让某个计数包含
	//     "毫秒之后才挂上的标签"，不可能把 id 集合之外的模型算进来。
	FacetCountsForModels(ctx context.Context, ids []domain.ModelID) ([]domain.FacetCount, error)
	// SuggestVisible 返回可见集合内的标签联想。
	//
	// 计数口径跟随默认收敛模式；无关键词/分面筛选时与分面一致（同一套可见性 +
	// 同一套归一），因此前端可以拿联想计数直接填分面徽标而不会出现两个数字。
	SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error)
	// PatchMetadata 更新显示名与普通标签，返回新 row_version。
	PatchMetadata(ctx context.Context, id domain.ModelID, expectedRowVersion int64, patch domain.MetadataPatch, now time.Time) (int64, error)
	// UpdateSearchKey 重算检索键（NFKC + casefold + 空白归一）。
	UpdateSearchKey(ctx context.Context, id domain.ModelID, searchKey string) error
	// SetState 更新状态与已发布/候选版本指针。
	SetState(ctx context.Context, id domain.ModelID, state domain.ModelState, published, candidate *domain.RevisionID, now time.Time) error
	// ListPending 返回待审队列（需裁剪：调用方按自身可见性决定是否脱敏）。
	ListPending(ctx context.Context, vis domain.VisibilityFilter, after *domain.CursorPosition, limit int) ([]domain.ReviewItem, error)
	// CountVisibleWithTag 统计可见集合内引用某标签的模型数；用于策略变更前的影响面展示。
	CountVisibleWithTag(ctx context.Context, vis domain.VisibilityFilter, tagID domain.TagID) (int, error)
	// TagsForModel 返回模型当前挂载的标签。
	TagsForModel(ctx context.Context, id domain.ModelID) ([]domain.Tag, error)
	Detail(ctx context.Context, vis domain.VisibilityFilter, id domain.ModelID) (*domain.ModelDetail, error)
	// AssignGroup 计算并写入组归属（ingest 与历史回填调用）。
	//
	// groupKey 为空表示"不分组"：实现不得写入 group_id（保持 NULL），也不得建组。
	// group_locked=1 的模型只更新 versionLabel/versionSort，不改 group_id
	// （依据 spec §3.2 的 group_locked 列与 §9 的并发/人工覆盖规则：
	// 人工调整过的归属不被自动分组覆盖）。
	AssignGroup(ctx context.Context, modelID domain.ModelID, groupKey, title string, versionLabel string, versionSort int64, now time.Time) error
	// Versions 返回同组内**当前主体可见**的版本，按 version_sort 降序（同值按
	// updated_at DESC, id ASC）。
	//
	// 可见性过滤先于收敛：被 ACL 挡掉的版本既不出现也不计数。不复用 group_id 的上层
	// 推断，实现必须自己按 modelID 找到其组（未分组时即该模型自身）。
	Versions(ctx context.Context, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error)
}

// GroupRepo 是模型组（同模型多版本，ADR 0003）的存储端口。
//
// 与 Tx 内的仓储不同，本端口由组合根直接注入（app.Deps.Groups），因为历史回填与
// 管理端组操作需要独立于目录事务的批量写入；组操作不参与可见性判定，
// 与权限相关的判定仍留在 ModelRepo.Detail/Versions。
type GroupRepo interface {
	// Ensure 按 group_key 取或建，返回持久化后的组。
	//
	// 幂等：同一 groupKey 并发/重复调用返回同一个组，且不覆盖已有的 title 与 manual
	// （自动分组只负责建立，人工改名后 manual=1 必须保留）。
	// id 与 CreatedAt 由实现生成：适配器里没有 IDGen，实现可用确定性派生（如
	// groupKey 的摘要）或 crypto/rand，但必须保证同一 groupKey 只对应一个 id。
	Ensure(ctx context.Context, groupKey, title string, now time.Time) (*domain.ModelGroup, error)
	// Get 按 id 取组；不存在返回 domain.ErrNotFound。
	Get(ctx context.Context, id domain.ModelGroupID) (*domain.ModelGroup, error)
	// List 返回**至少有一个成员**的组（仅管理端；不受可见性限制，MemberCount 为全量
	// 成员数）。空组（memberCount=0）不出现：拆分把成员全部移走后原组会成为空壳，
	// 管理端列表不该被它灌满；**行仍留在库里**（本版没有删除组的命令），Get 仍能按 id
	// 取到它（memberCount=0）。
	List(ctx context.Context) ([]domain.ModelGroup, error)
	// Rename 改组标题并置 manual=1（人工命名后自动分组不再覆盖）；组不存在返回
	// domain.ErrNotFound。
	Rename(ctx context.Context, id domain.ModelGroupID, title string, now time.Time) error
	// AssignMembers 把模型移入组（groupID 为空表示移出到"独立"），并设置 group_locked。
	//
	// locked=true 表示这是人工决定，之后 ingest 的自动分组不再改动归属。空 modelIDs
	// 是空操作；不存在的模型返回 domain.ErrNotFound（不静默忽略）。
	AssignMembers(ctx context.Context, groupID domain.ModelGroupID, modelIDs []domain.ModelID, locked bool, now time.Time) error
	// Members 返回组内成员（每个版本一行 ModelSummary，含版本号与版本数）。
	//
	// 管理端视图：不做可见性收敛，但也不因此获得任何资产读取能力——
	// 预览仍走 /models/{id} 的可见性判定。
	Members(ctx context.Context, id domain.ModelGroupID) ([]domain.ModelSummary, error)
}

// RevisionRepo 是版本与发布指针。
type RevisionRepo interface {
	Get(ctx context.Context, id domain.RevisionID) (*domain.ModelRevision, error)
	Create(ctx context.Context, r domain.ModelRevision) error
	ListByModel(ctx context.Context, id domain.ModelID) ([]domain.ModelRevision, error)
	// CandidateForSource 返回某来源的候选版本及其输入代次。
	CandidateForSource(ctx context.Context, sourceID domain.SourceID) (*domain.ModelRevision, error)
	// Publish 以代次 CAS 发布；代次不符返回 domain.ErrPreconditionFailed。
	Publish(ctx context.Context, id domain.RevisionID, expectedGeneration int64, now time.Time) error
	SetCapability(ctx context.Context, id domain.RevisionID, caps domain.CapabilitySet, diagnostics []domain.Diagnostic) error
}

// TagRepo 是标签定义、别名与关联。
type TagRepo interface {
	Get(ctx context.Context, id domain.TagID) (*domain.Tag, error)
	ByCanonical(ctx context.Context, t domain.TagType, canonical string) (*domain.Tag, error)
	Create(ctx context.Context, t domain.Tag) error
	List(ctx context.Context, t *domain.TagType, afterID domain.TagID, limit int) ([]domain.Tag, error)
	ListAll(ctx context.Context) ([]domain.Tag, error)
	Rename(ctx context.Context, id domain.TagID, name, canonical string) error
	AliasOf(ctx context.Context, t domain.TagType, alias string) (*domain.TagAlias, error)
	AddAlias(ctx context.Context, a domain.TagAlias) error
	Merge(ctx context.Context, from domain.TagID, into domain.TagID) error
	Delete(ctx context.Context, id domain.TagID) error
	// CountReferences 返回引用该标签的模型数（不受可见性限制，仅供管理员校验删除）。
	CountReferences(ctx context.Context, id domain.TagID) (int, error)
}

// PolicyRepo 是受限标签策略。
type PolicyRepo interface {
	// All 返回全部受限标签策略，供可见集解析与单条判定使用。
	All(ctx context.Context) ([]domain.TagPolicy, error)
	ForTag(ctx context.Context, tagID domain.TagID) (*domain.TagPolicy, error)
	// Set 用给定组集合整体替换策略；空集合表示任何人都不可读。
	Set(ctx context.Context, tagID domain.TagID, groupIDs []domain.GroupID, now time.Time) error
	// SetIfMatch 是带版本条件的整体替换（If-Match 的语义落点）。
	//
	// expected == nil 表示调用方没带 If-Match（无条件覆盖）；
	// expected 指向 0 表示"我认为这条策略还不存在"；其余表示"我认为当前版本是它"。
	// 返回 applied=false 表示条件不成立（调用方回 412）且**没有写入任何东西**。
	//
	// 为什么必须由仓储实现条件写：REPEATABLE READ 下"先读版本再写"挡不住丢失更新——
	// 两个事务可以读到同一个版本然后都写成功。而这条写路径改的是**授权的允许组**，
	// 丢失更新的后果是"撤销授权被陈旧客户端静默回滚"（ADR 0010）。
	SetIfMatch(ctx context.Context, tagID domain.TagID, groupIDs []domain.GroupID,
		expected *int64, now time.Time) (applied bool, err error)
	Delete(ctx context.Context, tagID domain.TagID) error
}

// RootRepo 是可信根目录配置。
type RootRepo interface {
	Create(ctx context.Context, r domain.Root) error
	Get(ctx context.Context, id domain.RootID) (*domain.Root, error)
	List(ctx context.Context) ([]domain.Root, error)
	SetEnabled(ctx context.Context, id domain.RootID, enabled bool) error
	// SetTrusted 设置根目录的可信标记；置 true 即允许无沙箱解码该根内容（需写审计）。
	SetTrusted(ctx context.Context, id domain.RootID, trusted bool) error
	// SetFilenameTags 开启/关闭该根的「文件名 ↔ 自定义标签」双向同步（见 ADR 0002）。
	// 开启后本管理器会重命名该根下的源文件，必须写审计。
	SetFilenameTags(ctx context.Context, id domain.RootID, enabled bool) error
	// SetDownloadEnabled 收紧/放开该根的原包下载（全局开关之外的第二道开关，设计稿 §6）。
	//
	// 与 SetTrusted/SetFilenameTags 同形：只持久化，0 行 → domain.ErrNotFound。
	// 审计由管理端点负责（本端口不写审计）。
	SetDownloadEnabled(ctx context.Context, id domain.RootID, enabled bool) error
}

// SourceRepo 是来源登记与对账状态。
type SourceRepo interface {
	Get(ctx context.Context, id domain.SourceID) (*domain.Source, error)
	ByPath(ctx context.Context, rootID domain.RootID, relPath string) (*domain.Source, error)
	ListByRoot(ctx context.Context, rootID domain.RootID) ([]domain.Source, error)
	// Upsert 按 (root_id, rel_path) 写入；返回持久化后的记录。
	Upsert(ctx context.Context, s domain.Source) (*domain.Source, error)
	// MarkMissingNotSeen 只在本轮完整对账成功后调用：把 scan_generation 落后的来源标为 missing。
	MarkMissingNotSeen(ctx context.Context, rootID domain.RootID, scanGeneration int64, now time.Time) (int64, error)
	SetStatus(ctx context.Context, id domain.SourceID, status domain.SourceStatus, now time.Time) error
	// Rename 更新来源的相对路径（文件名同步改名后调用）。
	//
	// 冲突（同根下新路径已存在）返回 domain.ErrPreconditionFailed，调用方负责把文件改回去；
	// 实现不得顺带改 ID / CreatedAt（模型与标签必须跟随原记录）。
	Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error
}

// JobRepo 是持久队列。租约为 compare-and-set 语义。
type JobRepo interface {
	// Enqueue 以 dedupe_key 去重：若存在 queued/running 的同键作业则返回已有 ID。
	Enqueue(ctx context.Context, j domain.Job) (id domain.JobID, created bool, err error)
	// Claim 领走一个可执行作业。没有可领作业时返回 domain.ErrNotFound
	// （不是空作业、也不是 nil），调用方可据此区分「空闲」与「出错」。
	Claim(ctx context.Context, owner string, now time.Time, lease time.Duration) (*domain.Job, error)
	Renew(ctx context.Context, id domain.JobID, owner string, now time.Time, lease time.Duration) error
	// Finish 只能由当前持有租约的 owner 完成；否则返回 domain.ErrPreconditionFailed。
	//
	// state=domain.JobQueued 表示「重新排队」（暂态错误重试）：实现必须清空租约字段，
	// 且不得写入 finished_at，使作业可被下一次 Claim 领走。其它终态才写 finished_at。
	Finish(ctx context.Context, id domain.JobID, owner string, state domain.JobState, lastError string, now time.Time) error
	Get(ctx context.Context, id domain.JobID) (*domain.Job, error)
	ListByState(ctx context.Context, state domain.JobState, limit int) ([]domain.Job, error)
	// RequeueExpired 把租约过期且 running 的作业重新排队。
	RequeueExpired(ctx context.Context, now time.Time) (int64, error)
}

// ArtifactRepo 登记已发布衍生物。
type ArtifactRepo interface {
	Create(ctx context.Context, artifacts []domain.PreviewArtifact) error
	ListByRevision(ctx context.Context, id domain.RevisionID) ([]domain.PreviewArtifact, error)
	Get(ctx context.Context, id domain.ArtifactID) (*domain.PreviewArtifact, error)
}

// AuditRepo 追加与查询审计。
type AuditRepo interface {
	Append(ctx context.Context, e domain.AuditEvent) error
	List(ctx context.Context, f domain.AuditFilter) ([]domain.AuditEvent, error)
}

// SettingsRepo 维护策略代次与目录代次；同一事务内与变更一起提交。
type SettingsRepo interface {
	Epochs(ctx context.Context) (policyEpoch, catalogEpoch int64, err error)
	BumpPolicy(ctx context.Context, now time.Time) error
	BumpCatalog(ctx context.Context, now time.Time) error
}

// Clock 是可注入时钟；测试与游标逻辑不得直接读 time.Now。
type Clock interface{ Now() time.Time }

// IDGen 生成不透明 ID；实现必须使用 crypto/rand。
type IDGen interface{ NewID(prefix string) string }

// PasswordHasher 是 Argon2id 抽象（参数随硬件校准，见 docs/operations）。
type PasswordHasher interface {
	Hash(password string) (string, error)
	Verify(hash, password string) (bool, error)
}

// SessionIssuer 签发与校验会话令牌；明文令牌只出现在 Cookie 中。
type SessionIssuer interface {
	// Issue 返回明文令牌与持久化用摘要。
	Issue() (token string, digest []byte, err error)
	Digest(token string) []byte
}

// BindingRepo 是「原包 ↔ 明文预览源」绑定（设计稿 §5.2）。
type BindingRepo interface {
	// Create 建立绑定；同一原包已有有效绑定时返回 domain.ErrPreconditionFailed。
	Create(ctx context.Context, b domain.PreviewBinding) error
	Get(ctx context.Context, id string) (*domain.PreviewBinding, error)
	ByPackage(ctx context.Context, packageSourceID domain.SourceID) (*domain.PreviewBinding, error)
	List(ctx context.Context, limit int) ([]domain.PreviewBinding, error)
	// Invalidate 失效一个绑定并记录原因；重复失效幂等。
	Invalidate(ctx context.Context, id, reason string, now time.Time) error
	// InvalidateByPackageDigestMismatch 在来源内容变化后调用：凡 package_digest 与当前摘要
	// 不一致的有效绑定都被失效。返回失效数量。
	InvalidateByPackageDigestMismatch(ctx context.Context, packageSourceID domain.SourceID, currentDigest string, now time.Time) (int64, error)
}
