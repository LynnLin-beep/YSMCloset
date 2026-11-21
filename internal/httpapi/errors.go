package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// errPayloadTooLarge 是请求体超限的内部哨兵；映射为 413。
var errPayloadTooLarge = errors.New("httpapi: payload too large")

// errDuplicateVersion 是「并入后同组出现相同版本号」的对外码载体。
//
// 用例层（app.MergeGroup）只返回通用 domain.ErrConflict（T6 签名已冻结，错误不带码），
// 而设计稿 §5.3 要求这个场景对外的码是 DUPLICATE_VERSION；merge 处理器因此把它包一层，
// classify 再翻译成具体码。好处是"哪里能产生 409"仍由用例层决定，
// 而稳定码（以及它们的先后顺序）集中在本文件，不散落在 handler 里。
var errDuplicateVersion = fmt.Errorf("%w: duplicate version label in group", domain.ErrConflict)

// errSourceUnavailable / errDownloadDisabled 是下载端点的两个具体码载体。
//
// 与 errDuplicateVersion 同一个套路：用例层只返回通用哨兵（T8 签名已冻结），
// 由 handler 把它们包成"带稳定码"的错误，classify 再翻译。下载用例里
//   - domain.ErrConflict 只有"源不可用"（未发布 / 来源非 active）一种含义；
//   - domain.ErrForbidden 只有"下载未开启"（全局或根）一种含义。
//
// 因此这两个具体码不会与其它用例的 409/403 混淆，顺序上仍排在通用码之前。
var (
	errSourceUnavailable = fmt.Errorf("%w: package source unavailable", domain.ErrConflict)
	errDownloadDisabled  = fmt.Errorf("%w: package download disabled", domain.ErrForbidden)
)

// 对外错误码。只使用稳定码，便于前端与测试分支判断。
const (
	codeUnauthorized       = "UNAUTHORIZED"
	codeForbidden          = "FORBIDDEN"
	codeNotFound           = "NOT_FOUND"
	codeCursorStale        = "CURSOR_STALE"
	codeConflict           = "CONFLICT"
	codeDuplicateVersion   = "DUPLICATE_VERSION"
	codeSourceUnavailable  = "SOURCE_UNAVAILABLE"
	codeDownloadDisabled   = "DOWNLOAD_DISABLED"
	codePreconditionFailed = "PRECONDITION_FAILED"
	codeValidationFailed   = "VALIDATION_FAILED"
	codeRateLimited        = "RATE_LIMITED"
	codePayloadTooLarge    = "PAYLOAD_TOO_LARGE"
	codeMethodNotAllowed   = "METHOD_NOT_ALLOWED"
	codeInternal           = "INTERNAL"
)

// 对外消息固定模板：不回显内部错误文本、不暗示资源是否存在。
const (
	msgUnauthorized       = "authentication required"
	msgForbidden          = "operation not permitted"
	msgNotFound           = "not found"
	msgCursorStale        = "cursor is stale; re-run the query"
	msgConflict           = "resource state does not allow this operation"
	msgDuplicateVersion   = "duplicate version label in group"
	msgSourceUnavailable  = "package source is unavailable"
	msgDownloadDisabled   = "package download is disabled"
	msgPreconditionFailed = "resource version conflict"
	msgValidationFailed   = "request validation failed"
	msgRateLimited        = "too many requests"
	msgPayloadTooLarge    = "request body too large"
	msgMethodNotAllowed   = "method not allowed"
	msgInternal           = "internal error"
)

// errorBody 是统一错误体（OpenAPI schema Error）。
type errorBody struct {
	Code      string              `json:"code"`
	Message   string              `json:"message"`
	RequestID string              `json:"requestId"`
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
	// domain.ErrPayloadTooLarge 是"要产出的数据超上限"（下载包），与上面"请求体超限"
	// 方向相反但对外同形：同一状态码 + 同一错误码，前端只需按 413 处理一次。
	case errors.Is(err, domain.ErrPayloadTooLarge):
		return http.StatusRequestEntityTooLarge, codePayloadTooLarge, msgPayloadTooLarge
	case errors.Is(err, domain.ErrUnauthorized):
		return http.StatusUnauthorized, codeUnauthorized, msgUnauthorized
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, codeNotFound, msgNotFound
	// 具体码排在通用的 ErrForbidden 之前：errDownloadDisabled 自身也 Is(ErrForbidden)。
	case errors.Is(err, errDownloadDisabled):
		return http.StatusForbidden, codeDownloadDisabled, msgDownloadDisabled
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden, codeForbidden, msgForbidden
	case errors.Is(err, domain.ErrPreconditionFailed):
		return http.StatusPreconditionFailed, codePreconditionFailed, msgPreconditionFailed
	case errors.Is(err, domain.ErrCursorStale):
		return http.StatusConflict, codeCursorStale, msgCursorStale
	// 具体码必须排在通用 ErrConflict 之前：errDuplicateVersion 自身也 Is(ErrConflict)。
	case errors.Is(err, errDuplicateVersion):
		return http.StatusConflict, codeDuplicateVersion, msgDuplicateVersion
	case errors.Is(err, errSourceUnavailable):
		return http.StatusConflict, codeSourceUnavailable, msgSourceUnavailable
	case errors.Is(err, domain.ErrConflict):
		return http.StatusConflict, codeConflict, msgConflict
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
