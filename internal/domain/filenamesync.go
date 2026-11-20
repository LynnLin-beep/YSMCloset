package domain

// 文件名 ↔ 自定义标签同步（ADR 0002）的报告类型。
//
// 为什么放在 domain 而不是 scanner：CLI、HTTP 与审计都要用同一份结构，
// 放在 scanner 里会让 httpapi/app 反向依赖具体实现包。

// FilenameSyncReason 是单个来源的处理结果/跳过原因（稳定字面量，供 UI 与日志）。
type FilenameSyncReason string

const (
	// FilenameSyncUnchanged：文件名与标签已一致，无需动作。
	FilenameSyncUnchanged FilenameSyncReason = "UNCHANGED"
	// FilenameSyncTagged：按文件名补上了标签（可能同时创建了标签定义）。
	FilenameSyncTagged FilenameSyncReason = "TAGGED"
	// FilenameSyncRenamed：按标签重命名了源文件。
	FilenameSyncRenamed FilenameSyncReason = "RENAMED"
	// FilenameSyncDisabled：该根未开启文件名同步。
	FilenameSyncDisabled FilenameSyncReason = "DISABLED"
	// FilenameSyncNoModel：来源还没有对应模型（尚未 ingest）。
	FilenameSyncNoModel FilenameSyncReason = "NO_MODEL"
	// FilenameSyncInvalidName：文件名无法解析（含路径分隔符、控制字符、超长词元等）。
	FilenameSyncInvalidName FilenameSyncReason = "INVALID_NAME"
	// FilenameSyncTooManyTokens：词元数超过上限。
	FilenameSyncTooManyTokens FilenameSyncReason = "TOO_MANY_TOKENS"
	// FilenameSyncTargetExists：目标文件名已存在（含大小写不敏感冲突），拒绝覆盖。
	FilenameSyncTargetExists FilenameSyncReason = "TARGET_EXISTS"
	// FilenameSyncWriteDenied：根目录不可写或权限不足。
	FilenameSyncWriteDenied FilenameSyncReason = "WRITE_DENIED"
	// FilenameSyncRenameFailed：os.Rename 失败。
	FilenameSyncRenameFailed FilenameSyncReason = "RENAME_FAILED"
	// FilenameSyncPersistFailed：文件已改名但数据库更新失败（已尝试改回）。
	FilenameSyncPersistFailed FilenameSyncReason = "PERSIST_FAILED"
)

// FilenameSyncEntry 是单个来源的处理明细。
type FilenameSyncEntry struct {
	SourceID   SourceID `json:"sourceId"`
	ModelID    ModelID  `json:"modelId,omitempty"`
	OldRelPath string   `json:"oldRelPath"`
	NewRelPath string   `json:"newRelPath,omitempty"`
	// CreatedTags 是本次新建的标签定义（规范名）。
	CreatedTags []string `json:"createdTags,omitempty"`
	// AttachedTags 是本次给模型挂上的已有标签（规范名）。
	AttachedTags []string `json:"attachedTags,omitempty"`
	// DetachedTags 是本次从模型上摘掉的标签（反向同步时文件名缺失的词元）。
	DetachedTags []string           `json:"detachedTags,omitempty"`
	Renamed      bool               `json:"renamed"`
	Reason       FilenameSyncReason `json:"reason"`
	Detail       string             `json:"detail,omitempty"`
}

// FilenameSyncReport 是一次同步/预演的结果。
type FilenameSyncReport struct {
	RootID RootID `json:"rootId"`
	// Apply 为 false 表示预演（只报告，不改文件/库）。
	Apply bool `json:"apply"`
	// Scanned 是遍历到的来源数。
	Scanned int `json:"scanned"`
	// Tagged 是补过标签的来源数；Renamed 是实际改名数（预演时计"将会改名"）。
	Tagged  int `json:"tagged"`
	Renamed int `json:"renamed"`
	// Skipped 是按原因未能处理的来源数。
	Skipped int                 `json:"skipped"`
	Entries []FilenameSyncEntry `json:"entries"`
	// Diagnostics 是全局问题（例如根未开启同步、根不可写）。
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
}
