package domain

import "time"

// Model 是目录中的模型聚合根。一个来源对应一个模型（首版不做自动合并）。
type Model struct {
	ID                  ModelID    `json:"id"`
	SourceID            SourceID   `json:"sourceId"`
	DisplayName         string     `json:"displayName"`
	SearchKey           string     `json:"-"`
	State               ModelState `json:"state"`
	PublishedRevisionID RevisionID `json:"publishedRevisionId,omitempty"`
	CandidateRevisionID RevisionID `json:"candidateRevisionId,omitempty"`
	RowVersion          int64      `json:"rowVersion"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
}

// Tag 是标签定义。Canonical 是归一后的唯一键，Name 保留原文。
type Tag struct {
	ID        TagID   `json:"id"`
	Type      TagType `json:"type"`
	Name      string  `json:"name"`
	Canonical string  `json:"canonical"`
}

// TagAlias 把别名映射到标签；同一类型别名不可指向不同标签。
type TagAlias struct {
	Alias     string  `json:"alias"`
	Type      TagType `json:"type"`
	TagID     TagID   `json:"tagId"`
	Canonical string  `json:"canonical"`
}

// MetadataPatch 是可编辑普通字段的增量补丁。
//
// 受控标签（受限标签与年龄分级）不在此结构中：它们只能经审核用例修改。
type MetadataPatch struct {
	DisplayName *string `json:"displayName,omitempty"`
	AddTags     []TagID `json:"addTags,omitempty"`
	RemoveTags  []TagID `json:"removeTags,omitempty"`
	// Notes 是版本备注（≤1000 字符，按版本记录，见 ADR 0003 §5）。
	//
	// 用指针表达三态：nil = 不改动既有备注；非 nil 空串 = 清空备注；
	// 非 nil 非空 = 覆盖。若用 string，则「不改」与「清空」无法区分，
	// PATCH 不带 notes 时会把已有备注抹掉。
	Notes *string `json:"notes,omitempty"`
}

// ModelSummary 是列表与检索返回的条目。
type ModelSummary struct {
	ID          ModelID       `json:"id"`
	DisplayName string        `json:"displayName"`
	State       ModelState    `json:"state"`
	RowVersion  int64         `json:"rowVersion"`
	UpdatedAt   time.Time     `json:"updatedAt"`
	Tags        []Tag         `json:"tags"`
	Capability  CapabilitySet `json:"capability"`
	// PreviewUnavailableReason 非空时说明为何没有可读预览（如 PREVIEW_UNAVAILABLE）。
	PreviewUnavailableReason string `json:"previewUnavailableReason,omitempty"`

	// GroupKey 是组键：该模型所属"同一模型"的归一名称。
	//
	// 未分组（历史回填前或适配器未参与收敛）时为 "model:<id>"，
	// 让每个模型自成一组的语义在 SQL 与 JSON 里保持一致（ADR 0003 §3）。
	GroupKey string `json:"groupKey"`
	// GroupTitle 是组标题：组内最早出现的原文写法（未分组时等于 DisplayName）。
	//
	// 与 GroupKey 分开是因为 GroupKey 已被归一（大小写/全半角/空白），只可用于比较，
	// 直接展示会把作者原写法吃掉。
	GroupTitle string `json:"groupTitle"`
	// VersionLabel 是版本号原文（如 "1.0"、"v2"）；空串表示该模型没有版本词元。
	VersionLabel string `json:"versionLabel"`
	// VersionSort 是版本号数值排序键（major*1e12+minor*1e6+patch，无版本号 = 0）。
	//
	// 必须用数值键：字符串比较会把 "1.10" 排到 "1.9" 之前（ADR 0003 §1）。
	VersionSort int64 `json:"versionSort"`
	// VersionCount 是同组版本数，收敛后列表里每条都 ≥ 1。
	//
	// 检索路径上只统计**当前主体可见**的版本：被 ACL 挡掉的版本不计数，否则
	// 列表条数与"共 N 个版本"徽标会互相矛盾。管理端 GroupRepo.Members 不做可见性
	// 收敛，那里返回的是组内全量成员数（与 ModelGroup.MemberCount 同口径）。
	VersionCount int `json:"versionCount"`
	// Notes 是版本备注（YSM mod 版本要求等），最多 1000 字符；空串表示没有备注。
	//
	// 备注不参与检索权重与权限判定（ADR 0003 §5）。
	Notes string `json:"notes,omitempty"`
}

// ModelDetail 是详情视图。
type ModelDetail struct {
	ModelSummary
	SourceID      SourceID         `json:"sourceId"`
	Published     *RevisionSummary `json:"publishedRevision,omitempty"`
	Candidate     *RevisionSummary `json:"candidateRevision,omitempty"`
	FormatFamily  string           `json:"formatFamily,omitempty"`
	FormatVersion string           `json:"formatVersion,omitempty"`
	Diagnostics   []Diagnostic     `json:"diagnostics,omitempty"`
	SourceStatus  SourceStatus     `json:"sourceStatus"`
	// Group 是所属组的展示信息；未分组时为 nil。
	Group *ModelGroup `json:"group,omitempty"`
	// Versions 是同组**当前主体可见**的版本列表（含正文这一条），按版本号降序。
	//
	// 与 GET /models/{id}/versions 同构：详情页据此直接渲染版本下拉，无需第二次请求。
	// 不可见版本不出现——与详情一致：不可见 = 不存在。
	Versions []ModelVersion `json:"versions,omitempty"`
}

// ModelGroupID 是模型组（model_groups 表）的标识。
//
// 与 identity 的 GroupID 是**两个不同的实体**，故意不共用类型：
// GroupID 指 ACL 用户组（domain.Group，Principal.Groups、TagPolicy.GroupIDs），
// ModelGroupID 指"同一模型的多个版本"的聚合（ADR 0003）。
// 若二者共用一个 string 类型，把 ACL 组 ID 传给 GroupRepo.AssignMembers 这类错误
// 不会被编译器拦住，只会静默写坏 group_id——这是可预见的越权/数据错位来源。
type ModelGroupID string

// ModelGroup 是"同一模型的多个版本"的聚合标识（ADR 0003）。
//
// 组只做展示收敛与选择入口，**永不下放权限**：标签、可见性、审核、发布状态
// 仍按 models（即每个版本）判定，因此分组不会扩大任何主体的可见范围。
type ModelGroup struct {
	// ID 是 model_groups 表主键；注意不是 ACL 用户组的 GroupID（见 ModelGroupID）。
	ID ModelGroupID `json:"id"`
	// GroupKey 是组键（归一后），组内唯一；组内成员共享它。
	GroupKey string `json:"groupKey"`
	// Title 是组标题，默认取组内最早出现的原文写法。
	Title string `json:"title"`
	// Manual 表示该组被人工创建或改过名（spec §3.1 `manual` 列）；为 true 时
	// 自动分组不再覆盖 Title。
	//
	// 注意：**成员**调整不置这一位。人工并入/拆出只写 `models.group_locked`（按版本），
	// 组行仍是自动建立的；把成员调整也写成 manual=1 会让自动分组永远不敢再改这个组的
	// 标题，与 spec §3.1 的口径不符。
	Manual bool `json:"manual"`
	// MemberCount 是组内成员数，**口径由调用方决定**（同一个字段两套语义，读的时候先看来源）：
	//   - 管理端列表/详情（GroupRepo.List/Get/Ensure，`ysmcloset groups list`、管理端 API）：
	//     组内**全量**成员数，不受可见性限制；
	//   - 详情/列表语境（ModelDetail.Group，以及列表里的 versionCount）：**可见版本数**，
	//     与 ModelSummary.VersionCount 同源——fillDetailVersions 用 VersionCount 覆盖它，
	//     否则 memberCount 会泄露"组里还有一个你看不见的版本"（ACL 侧信道）。
	// 新增读取路径时要明确选哪一边，不要顺手复用别的调用方填好的值。
	MemberCount int `json:"memberCount"`
	// CreatedAt 是组的建立时间（回填时取首条成员的入库时间）。
	CreatedAt time.Time `json:"createdAt"`
}

// ModelVersion 是组内一个可独立预览/下载的版本（即一条 models 记录）。
//
// 版本不是 revision：revision 是"同一来源的一代输入"，版本是作者发布的 1.0/2.0，
// 二者粒度不同（ADR 0003 §4）。因此这里用 ModelID 而不是 RevisionID 标识行。
type ModelVersion struct {
	// ModelID 是版本行的模型 ID；客户端选版本后用它去取预览/下载。
	ModelID ModelID `json:"modelId"`
	// VersionLabel 是版本号原文；空串表示该版本没有版本词元（未标版本）。
	VersionLabel string `json:"versionLabel"`
	// VersionSort 是数值排序键，排序以此为准（降序 = 从新到旧）。
	VersionSort int64 `json:"versionSort"`
	// State 是该版本自己的审核/发布状态（组级没有状态）。
	State ModelState `json:"state"`
	// Capability 是该版本的预览能力集合。
	Capability CapabilitySet `json:"capability"`
	// PreviewUnavailableReason 非空时说明为何该版本没有可读预览。
	PreviewUnavailableReason string `json:"previewUnavailableReason,omitempty"`
	// Notes 是该版本的备注；不同版本要求可能不同，因此按版本记录。
	Notes string `json:"notes,omitempty"`
	// IsCurrent 标记请求里指定的版本（详情/版本列表的入口版本），不是"最新版本"。
	//
	// 版本列表按版本号降序返回，但用户是从某一条正文进来的，UI 需要知道该高亮哪一行。
	IsCurrent bool `json:"isCurrent"`
}

// RevisionSummary 是版本的公开摘要；不含物理路径。
type RevisionSummary struct {
	ID            RevisionID    `json:"id"`
	ModelID       ModelID       `json:"modelId"`
	Generation    int64         `json:"generation"`
	FormatFamily  string        `json:"formatFamily,omitempty"`
	FormatVersion string        `json:"formatVersion,omitempty"`
	VersionBucket string        `json:"versionBucket,omitempty"`
	Capability    CapabilitySet `json:"capability"`
	Diagnostics   []Diagnostic  `json:"diagnostics,omitempty"`
	CreatedAt     time.Time     `json:"createdAt"`
}

// ModelRevision 是解析结果的持久记录，绑定输入代次与探测证据。
type ModelRevision struct {
	RevisionSummary
	InputDigest   string     `json:"inputDigest"`
	ProbeEvidence string     `json:"-"`
	IREDigest     string     `json:"-"`
	PublishedAt   *time.Time `json:"publishedAt,omitempty"`
}

// Root 是管理员配置的可信根目录。
type Root struct {
	ID      RootID `json:"id"`
	Path    string `json:"path"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
	// Trusted 表示管理员显式声明该根目录内容可信。
	//
	// 只有 trusted 根允许在沙箱不可用时解码；false 时保持 index-only（fail-closed）。
	// 变更必须经管理员接口并写审计。
	Trusted bool `json:"trusted"`
	// FilenameTags 表示该根参与「文件名 ↔ 自定义标签」双向同步（见 ADR 0002）。
	//
	// 默认 false：开启后本管理器会**重命名**该根下的源文件，属于破坏性写操作，
	// 必须由管理员显式开启。
	FilenameTags bool `json:"filenameTags"`
	// DownloadEnabled 表示该根是否允许下载原包（全局开关之外的第二道收紧）。
	//
	// 默认 true（列默认 1 = 不额外限制）：真正的总开关是 app.Config.AllowPackageDownload
	// （默认关）。因此下载要在两处都显式允许才成立，关闭任一处即可收紧（设计稿 §6）。
	DownloadEnabled bool      `json:"downloadEnabled"`
	CreatedAt       time.Time `json:"createdAt"`
}

// Source 是根目录下的一个候选模型来源。(RootID, RelPath) 唯一。
type Source struct {
	ID             SourceID     `json:"id"`
	RootID         RootID       `json:"rootId"`
	RelPath        string       `json:"relPath"`
	FileKind       FileKind     `json:"fileKind"`
	SizeBytes      int64        `json:"sizeBytes"`
	MTimeNS        int64        `json:"mtimeNs"`
	ContentDigest  string       `json:"contentDigest,omitempty"`
	Generation     int64        `json:"generation"`
	Status         SourceStatus `json:"status"`
	ScanGeneration int64        `json:"scanGeneration"`
	CreatedAt      time.Time    `json:"createdAt"`
	UpdatedAt      time.Time    `json:"updatedAt"`
}

// PreviewArtifact 是已发布衍生物的登记记录；未登记文件不可获取。
type PreviewArtifact struct {
	ID         ArtifactID `json:"id"`
	RevisionID RevisionID `json:"revisionId"`
	Kind       string     `json:"kind"` // ir | texture | mesh | audio
	MediaType  string     `json:"mediaType"`
	SizeBytes  int64      `json:"sizeBytes"`
	Digest     string     `json:"digest"`
	RelPath    string     `json:"-"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// ArtifactKindIR 是 IR 资源种类。
const ArtifactKindIR = "ir"
