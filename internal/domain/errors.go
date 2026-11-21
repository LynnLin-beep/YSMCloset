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
	// ErrConflict：资源当前状态不允许该操作。对外 409。
	//
	// 谁返回：模型组用例（人工并入导致同组两个相同版本号 → 409 DUPLICATE_VERSION）、
	// 原包下载用例（版本非 published 或来源非 active → 409 SOURCE_UNAVAILABLE）。
	//
	// 为什么不是 412：412 专指 If-Match / row_version 前置条件失败——客户端拿新版本号
	// 重发即可成功；而 ErrConflict 与客户端携带的版本号无关，重发同样的请求依旧失败，
	// 必须先改变资源状态（改版本号、恢复来源、重新发布）。混用会让前端的
	// "刷新后重试" 提示给出错误指引。
	ErrConflict = errors.New("conflict")
	// ErrDuplicateVersion：组并入时同组已存在相同版本号（ADR 0003 §9）。对外 409 DUPLICATE_VERSION。
	//
	// 为什么不复用 ErrConflict：状态码相同但**处置不同**——DUPLICATE_VERSION 要求客户端
	// 改掉其中一个版本号再重试，CONFLICT 往往是"资源状态变了，刷新再看"。
	// 若共用一个哨兵，任何新增的 ErrConflict 来源都会被误报成"版本号重复"，
	// 前端照着提示操作只会反复失败。
	//
	// 仍然包一层 ErrConflict：不关心细分码的调用方（含既有用例测试）可以继续按 409 处理。
	ErrDuplicateVersion = fmt.Errorf("%w: duplicate version label", ErrConflict)
	// ErrPayloadTooLarge：要返回的数据规模超过配置上限。对外 413。
	//
	// 谁返回：原包下载用例（目录估算或文件大小超过 Config.PackageMaxBytes → 413
	// PAYLOAD_TOO_LARGE）。httpapi 的请求体超限用的是包内私有哨兵，与此值同状态码
	// 但方向相反（一个拒收请求、一个拒绝产出响应）。
	//
	// 为什么不是 412：请求本身完全合法且 If-Match 匹配，失败原因是响应体的规模上限，
	// 属于"服务端配置决定的拒绝"，不是请求的前置条件不成立。
	ErrPayloadTooLarge = errors.New("payload too large")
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
