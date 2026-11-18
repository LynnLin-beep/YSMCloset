package domain

import "time"

// Job 是持久队列记录。租约过期可重领；旧租约不得完成任务。
type Job struct {
	ID             JobID      `json:"id"`
	Kind           JobKind    `json:"kind"`
	DedupeKey      string     `json:"-"`
	State          JobState   `json:"state"`
	Attempts       int        `json:"attempts"`
	LeaseOwner     string     `json:"-"`
	LeaseExpiresAt *time.Time `json:"-"`
	// Payload 是作业参数（如 root_id / source_id / generation），不含物理路径。
	Payload    string     `json:"payload,omitempty"`
	LastError  string     `json:"lastError,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// JobView 是管理端可见的作业状态（不含租约内部字段）。
type JobView struct {
	ID         JobID      `json:"id"`
	Kind       JobKind    `json:"kind"`
	State      JobState   `json:"state"`
	Attempts   int        `json:"attempts"`
	LastError  string     `json:"lastError,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// RetryPolicy 实现设计稿 §5.1 的重试口径：暂态错误最多重试三次，
// 不支持 / 损坏 / 超配额不自动重复。
type RetryPolicy struct {
	MaxAttempts int
}

// DefaultRetryPolicy 是首版默认值。
var DefaultRetryPolicy = RetryPolicy{MaxAttempts: 3}

// Retryable 报告给定错误分类是否值得自动重试。
func (p RetryPolicy) Retryable(attempts int, class ErrorClass) bool {
	if class != ErrorTransient {
		return false
	}
	return attempts < p.MaxAttempts
}

// ErrorClass 是错误分类，决定重试与诊断码。
type ErrorClass string

const (
	ErrorTransient   ErrorClass = "transient"
	ErrorUnsupported ErrorClass = "unsupported"
	ErrorCorrupt     ErrorClass = "corrupt"
	ErrorQuota       ErrorClass = "quota"
	ErrorDenied      ErrorClass = "denied"
)

// ScanReport 是一次对账的结果计数。只有完整成功才更新 missing 状态。
type ScanReport struct {
	RootID         RootID `json:"rootId"`
	ScanGeneration int64  `json:"scanGeneration"`
	// Complete 为 true 表示遍历完整成功，允许标记未见来源为 missing。
	Complete    bool          `json:"complete"`
	Candidates  int           `json:"candidates"`
	Added       int           `json:"added"`
	Changed     int           `json:"changed"`
	Unchanged   int           `json:"unchanged"`
	Missing     int           `json:"missing"`
	Errors      int           `json:"errors"`
	Diagnostics []Diagnostic  `json:"diagnostics,omitempty"`
	Duration    time.Duration `json:"durationMs"`
}
