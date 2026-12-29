// Package domain 定义 YSMCloset 的领域类型。本包不含 I/O，不依赖任何适配器。
//
// 冻结契约：以下类型与常量被 persistence/httpapi/search/preview 各层共享，
// 修改需同步 api/openapi.yaml、api/preview-ir.schema.json 与 docs/superpowers/plans 下计划。
package domain

import "time"

// 不透明 ID。路径与文件哈希都不是模型 ID（设计稿 §4.1）。
type (
	ModelID      string
	RevisionID   string
	TagID        string
	AliasType    string
	UserID       string
	GroupID      string
	SessionID    string
	RootID       string
	SourceID     string
	JobID        string
	ArtifactID   string
	AuditEventID string
)

// Role 是用户唯一角色。管理权不包含受限资产读取权（设计稿 §4.2）。
type Role string

const (
	RoleViewer Role = "viewer"
	RoleEditor Role = "editor"
	RoleAdmin  Role = "admin"
)

// Valid 报告角色是否为已知值。
func (r Role) Valid() bool {
	return r == RoleViewer || r == RoleEditor || r == RoleAdmin
}

// ModelState 是模型在目录中的当前状态。
type ModelState string

const (
	// ModelPendingReview：新来源或内容变化后等待管理员审核，不发布预览。
	ModelPendingReview ModelState = "pending_review"
	// ModelPublished：已审版本对外可见。
	ModelPublished ModelState = "published"
	// ModelRejected：审核拒绝，保持索引但不可读预览。
	ModelRejected ModelState = "rejected"
	// ModelUnavailable：来源失效（missing），停止发布旧预览。
	ModelUnavailable ModelState = "unavailable"
)

// TagType 是标签类型；同一类型内规范名唯一。
type TagType string

const (
	TagAuthor    TagType = "author"
	TagWork      TagType = "work"
	TagCharacter TagType = "character"
	TagRating    TagType = "rating"
	TagCustom    TagType = "custom"
)

// Valid 报告标签类型是否为已知值。
func (t TagType) Valid() bool {
	switch t {
	case TagAuthor, TagWork, TagCharacter, TagRating, TagCustom:
		return true
	}
	return false
}

// FacetTypes 是检索分面顺序（与 REST 参数名一致）。
var FacetTypes = []TagType{TagAuthor, TagWork, TagCharacter, TagRating, TagCustom}

// FileKind 是来源的容器类型。
type FileKind string

const (
	FileDir FileKind = "dir"
	FileZip FileKind = "zip"
	FileYSM FileKind = "ysm"
)

// SourceStatus 是来源在最近一次完整对账后的状态。
type SourceStatus string

const (
	SourceActive  SourceStatus = "active"
	SourceMissing SourceStatus = "missing"
	SourcePending SourceStatus = "pending"
)

// CapabilityStatus 表示某一预览能力对该版本是否可用。
type CapabilityStatus string

const (
	CapabilityOK          CapabilityStatus = "ok"
	CapabilityPartial     CapabilityStatus = "partial"
	CapabilityUnavailable CapabilityStatus = "unavailable"
)

// CapabilitySet 分别报告索引、静态、轮盘三种能力（设计稿 §5.1）。
type CapabilitySet struct {
	Indexed CapabilityStatus `json:"indexed"`
	Static  CapabilityStatus `json:"static"`
	Wheel   CapabilityStatus `json:"wheel"`
}

// JobKind 是持久作业类型。
type JobKind string

const (
	JobScanRoot      JobKind = "scan_root"
	JobIngestSource  JobKind = "ingest_source"
	JobClassifyModel JobKind = "classify_model"
)

// JobState 是作业状态机取值。
type JobState string

const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobCanceled  JobState = "canceled"
)

// Diagnostic 是结构化诊断：不回显原始本机路径。
type Diagnostic struct {
	Code    string `json:"code"`
	ScopeID string `json:"scopeId,omitempty"`
	Message string `json:"message,omitempty"`
}

// Time 精度统一到 UTC 纳秒，便于比较与游标编码。
func Time(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
