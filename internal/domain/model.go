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
	FilenameTags bool      `json:"filenameTags"`
	CreatedAt    time.Time `json:"createdAt"`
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
