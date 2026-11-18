package domain

import (
	"errors"
	"fmt"
)

// 哨兵错误。httpapi 只依据这些值映射状态码，不解析错误文本。
var (
	// ErrNotFound：资源不存在或当前用户不可见。对外统一 404。
	ErrNotFound = errors.New("not found")
	// ErrForbidden：主体无该操作权限（角色不足）。对外 403。
	ErrForbidden = errors.New("forbidden")
	// ErrPreconditionFailed：If-Match / row_version 冲突。对外 412。
	ErrPreconditionFailed = errors.New("precondition failed")
	// ErrCursorStale：游标绑定的筛选、用户或代次已变化。对外 409 CURSOR_STALE。
	ErrCursorStale = errors.New("cursor stale")
	// ErrValidation：请求体或参数验证失败。对外 422。
	ErrValidation = errors.New("validation failed")
	// ErrRateLimited：登录或写请求超出速率。对外 429。
	ErrRateLimited = errors.New("rate limited")
	// ErrUnauthorized：未认证或会话失效。对外 401。
	ErrUnauthorized = errors.New("unauthorized")
	// ErrUnsupported：格式不受支持（仅索引路径）。对外 200 带能力标记，不当作错误。
	ErrUnsupported = errors.New("unsupported format")
)

// FieldError 携带字段级验证细节，用于 422 响应体 details。
type FieldError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// ValidationError 汇总字段级错误。
type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	if len(e.Fields) == 0 {
		return "validation failed"
	}
	return fmt.Sprintf("validation failed: %s (%s)", e.Fields[0].Field, e.Fields[0].Reason)
}

// Unwrap 让 errors.Is(err, ErrValidation) 成立。
func (e *ValidationError) Unwrap() error { return ErrValidation }

// NewValidation 构造字段级验证错误。
func NewValidation(fields ...FieldError) *ValidationError { return &ValidationError{Fields: fields} }
