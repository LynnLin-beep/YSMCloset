package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// errPayloadTooLarge 是请求体超限的内部哨兵；映射为 413。
var errPayloadTooLarge = errors.New("httpapi: payload too large")

// 对外错误码。只使用稳定码，便于前端与测试分支判断。
const (
	codeUnauthorized       = "UNAUTHORIZED"
	codeForbidden          = "FORBIDDEN"
	codeNotFound           = "NOT_FOUND"
	codeCursorStale        = "CURSOR_STALE"
	codePreconditionFailed = "PRECONDITION_FAILED"
	codeValidationFailed   = "VALIDATION_FAILED"
	codeRateLimited        = "RATE_LIMITED"
	codePayloadTooLarge    = "PAYLOAD_TOO_LARGE"
	codeMethodNotAllowed   = "METHOD_NOT_ALLOWED"
	codeUnsupportedMedia   = "UNSUPPORTED_MEDIA_TYPE"
	codeInternal           = "INTERNAL"
)

// 对外消息固定模板：不回显内部错误文本、不暗示资源是否存在。
const (
	msgUnauthorized       = "authentication required"
	msgForbidden          = "operation not permitted"
	msgNotFound           = "not found"
	msgCursorStale        = "cursor is stale; re-run the query"
	msgPreconditionFailed = "resource version conflict"
	msgValidationFailed   = "request validation failed"
	msgRateLimited        = "too many requests"
	msgPayloadTooLarge    = "request body too large"
	msgMethodNotAllowed   = "method not allowed"
	msgUnsupportedMedia   = "unsupported media type"
	msgInternal           = "internal error"
)

// errorBody 是统一错误体（OpenAPI schema Error）。
type errorBody struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	RequestID string            `json:"requestId"`
	Details   []domain.FieldError `json:"details,omitempty"`
}

// classify 把哨兵错误映射为状态码与稳定错误码。
// 顺序即语义优先级：404 先于 403，403 先于 412（批量操作判定顺序）。
func classify(err error) (status int, code, message string) {
	switch {
	case err == nil:
		return http.StatusInternalServerError, codeInternal, msgInternal
	case errors.Is(err, errPayloadTooLarge):
		return http.StatusRequestEntityTooLarge, codePayloadTooLarge, msgPayloadTooLarge
	case errors.Is(err, domain.ErrUnauthorized):
		return http.StatusUnauthorized, codeUnauthorized, msgUnauthorized
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, codeNotFound, msgNotFound
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden, codeForbidden, msgForbidden
	case errors.Is(err, domain.ErrPreconditionFailed):
		return http.StatusPreconditionFailed, codePreconditionFailed, msgPreconditionFailed
	case errors.Is(err, domain.ErrCursorStale):
		return http.StatusConflict, codeCursorStale, msgCursorStale
	case errors.Is(err, domain.ErrValidation):
		return http.StatusUnprocessableEntity, codeValidationFailed, msgValidationFailed
	case errors.Is(err, domain.ErrRateLimited):
		return http.StatusTooManyRequests, codeRateLimited, msgRateLimited
	}
	return http.StatusInternalServerError, codeInternal, msgInternal
}

// fail 把用例层错误写成对外响应。仅 ValidationError 会带 details。
func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	status, code, message := classify(err)
	if status >= http.StatusInternalServerError {
		// 内部错误只进本地日志：客户端只看到稳定码与 requestId。
		s.cfg.Logf("httpapi: internal error serving %s %s: %v", r.Method, r.URL.Path, err)
	}
	body := errorBody{Code: code, Message: message, RequestID: requestIDFrom(r.Context())}
	var verr *domain.ValidationError
	if errors.As(err, &verr) && len(verr.Fields) > 0 {
		body.Details = verr.Fields
	}
	writeJSON(w, status, body)
}

// writeJSON 序列化后一次性写出；序列化失败不会留下半截响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	buf, err := json.Marshal(v)
	if err != nil {
		http.Error(w, msgInternal, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf)
}

// writeNoContent 是 204 响应：显式清掉 Content-Type，避免空 JSON 声明。
func writeNoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// decodeBody 解析 JSON 请求体：限制 1 MiB、禁止未知字段（OpenAPI additionalProperties: false）。
func (s *server) decodeBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return domain.NewValidation(domain.FieldError{Field: "body", Reason: "REQUIRED"})
	}
	if r.ContentLength > s.cfg.MaxBodyBytes {
		return errPayloadTooLarge
	}
	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errPayloadTooLarge
		}
		if errors.Is(err, io.EOF) {
			return domain.NewValidation(domain.FieldError{Field: "body", Reason: "REQUIRED"})
		}
		// 不回显原始 JSON 解析错误（可能包含攻击者可控内容）。
		return domain.NewValidation(domain.FieldError{Field: "body", Reason: "INVALID"})
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return domain.NewValidation(domain.FieldError{Field: "body", Reason: "MULTIPLE_VALUES"})
	}
	return nil
}

// invalid 构造字段级校验错误。
func invalid(field, reason string) error {
	return domain.NewValidation(domain.FieldError{Field: field, Reason: reason})
}

// invalidFields 构造多字段校验错误。
func invalidFields(fields ...domain.FieldError) error {
	return domain.NewValidation(fields...)
}
