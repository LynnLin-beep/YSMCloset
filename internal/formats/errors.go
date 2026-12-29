package formats

import (
	"errors"
	"fmt"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ErrorClass 与 domain.ErrorClass 同义，便于调用方按分类决定重试策略。
type ErrorClass = domain.ErrorClass

// 错误分类别名（与 api/worker-protocol.md 的 status=error.error.class 一致）。
const (
	ClassTransient   = domain.ErrorTransient
	ClassUnsupported = domain.ErrorUnsupported
	ClassCorrupt     = domain.ErrorCorrupt
	ClassQuota       = domain.ErrorQuota
	ClassDenied      = domain.ErrorDenied
)

// 稳定错误码。对外只暴露这些码，不回显原始路径。
const (
	// CodeUntrustedDecodeDisabled：沙箱门控关闭，只做 probe + 索引（设计稿 §5.3、§9 M0）。
	CodeUntrustedDecodeDisabled = "UNTRUSTED_DECODE_DISABLED"
	// CodeTrustedDecodeNoSandbox：管理员显式声明可信根，在无沙箱环境解码。
	//
	// 这是**风险可见化**的诊断：它不表示失败，但必须出现在能力/诊断列表里，
	// 让审核者知道该预览来自「操作员担保」而非「隔离执行」。
	CodeTrustedDecodeNoSandbox = "TRUSTED_DECODE_WITHOUT_SANDBOX"
	// 容器与条目访问。
	CodeUnrecognizedContainer = "UNRECOGNIZED_CONTAINER"
	CodeUnreadableSnapshot    = "UNREADABLE_SNAPSHOT"
	CodeNotDirectory          = "NOT_DIRECTORY"
	CodeUnknownEntry          = "UNKNOWN_ENTRY"
	CodeEntryTooLarge         = "ENTRY_TOO_LARGE"
	CodeArchiveTooLarge       = "ARCHIVE_TOO_LARGE"
	CodeDepthLimit            = "DEPTH_LIMIT"
	CodePathCaseCollision     = "PATH_CASE_COLLISION"
	CodeUnsafePath            = "UNSAFE_PATH"
	CodeSymlinkRejected       = "SYMLINK_REJECTED"
	CodeNestedArchive         = "NESTED_ARCHIVE_SKIPPED"
	CodeAmbiguousRoot         = "AMBIGUOUS_ROOT"
	CodeNoModelRoot           = "NO_MODEL_ROOT"
	CodeYSMDecodeUnsupported  = "YSM_DECODE_UNSUPPORTED"
	// ZIP 专项上限。
	CodeZipEntryLimit   = "ZIP_ENTRY_LIMIT"
	CodeZipExtractLimit = "ZIP_EXTRACT_LIMIT"
	CodeZipEntryBytes   = "ZIP_ENTRY_BYTES"
	CodeZipCorrupt      = "ZIP_CORRUPT"
	// 模型内容。
	CodeMissingGeometry = "MISSING_GEOMETRY"
	CodeInvalidJSON     = "INVALID_JSON"
	CodeBoneLimit       = "BONE_LIMIT"
	CodeDuplicateBone   = "DUPLICATE_BONE"
	CodeUnknownBone     = "UNKNOWN_BONE"
	CodeCubeLimit       = "CUBE_LIMIT"
	CodeMenuTruncated   = "MENU_TRUNCATED"
	CodeTextureLimit    = "TEXTURE_LIMIT"
	CodeTextureTooLarge = "TEXTURE_TOO_LARGE"
	CodeTextureType     = "TEXTURE_UNSUPPORTED_TYPE"
	CodeMissingTexture  = "TEXTURE_MISSING"
	CodeBrokenAnimation = "BROKEN_ANIMATION"
	CodeMissingClip     = "MISSING_CLIP"
	// worker 边界。
	CodeWorkerProtocolMismatch = "WORKER_PROTOCOL_MISMATCH"
	CodeWorkerStdoutLimit      = "WORKER_STDOUT_LIMIT"
	CodeWorkerTimeout          = "WORKER_TIMEOUT"
	CodeWorkerExit             = "WORKER_EXIT"
	CodeWorkerStart            = "WORKER_START_FAILED"
	CodeWorkerMalformed        = "WORKER_MALFORMED_RESPONSE"
	CodeWorkerRequestID        = "WORKER_REQUEST_ID_MISMATCH"
	CodeWorkerPathEscape       = "WORKER_PATH_ESCAPE"
	CodeWorkerUndeclaredFile   = "WORKER_UNDECLARED_FILE"
	CodeWorkerDigestMismatch   = "WORKER_DIGEST_MISMATCH"
	CodeWorkerSizeMismatch     = "WORKER_SIZE_MISMATCH"
	CodeWorkerMissingFile      = "WORKER_MISSING_FILE"
)

// 哨兵值：调用方用 errors.Is 判定，不解析错误文本。
var (
	ErrQuota          = errors.New("formats: quota exceeded")
	ErrCorrupt        = errors.New("formats: corrupt input")
	ErrUnsupported    = errors.New("formats: unsupported input")
	ErrDenied         = errors.New("formats: denied")
	ErrTransient      = errors.New("formats: transient failure")
	ErrDecodeDisabled = errors.New("formats: untrusted decode disabled")
)

// CodeError 是带分类与稳定错误码的适配器错误。
type CodeError struct {
	Class   ErrorClass
	Code    string
	Message string
	// Cause 是可选的底层错误（不外泄给客户端）。
	Cause error
}

// Error 实现 error。消息里不含本机绝对路径。
func (e *CodeError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("formats[%s]: %s", e.Class, e.Code)
	}
	return fmt.Sprintf("formats[%s]: %s: %s", e.Class, e.Code, e.Message)
}

// Unwrap 暴露底层原因，便于日志与 errors.Is。
func (e *CodeError) Unwrap() error { return e.Cause }

// Is 让 errors.Is 同时匹配分类哨兵与具体哨兵。
func (e *CodeError) Is(target error) bool {
	switch target {
	case ErrQuota:
		return e.Class == ClassQuota
	case ErrCorrupt:
		return e.Class == ClassCorrupt
	case ErrUnsupported:
		return e.Class == ClassUnsupported
	case ErrDenied:
		return e.Class == ClassDenied
	case ErrTransient:
		return e.Class == ClassTransient
	case ErrDecodeDisabled:
		return e.Code == CodeUntrustedDecodeDisabled
	case domain.ErrUnsupported:
		return e.Class == ClassUnsupported
	case domain.ErrValidation:
		return e.Class == ClassCorrupt || e.Class == ClassQuota
	}
	return false
}

// newError 构造 CodeError。
func newError(class ErrorClass, code, format string, args ...any) *CodeError {
	return &CodeError{Class: class, Code: code, Message: fmt.Sprintf(format, args...)}
}

// IsQuota 报告错误是否属于配额超限（不自动重试）。
func IsQuota(err error) bool { return errors.Is(err, ErrQuota) }

// IsCorrupt 报告错误是否属于输入损坏。
func IsCorrupt(err error) bool { return errors.Is(err, ErrCorrupt) }

// ErrorCode 返回错误携带的稳定码；非 CodeError 返回空串。
func ErrorCode(err error) string {
	var ce *CodeError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// ErrorClassOf 返回错误分类；非分类错误按 transient 处理（保守重试）。
func ErrorClassOf(err error) ErrorClass {
	var ce *CodeError
	if errors.As(err, &ce) {
		return ce.Class
	}
	return ClassTransient
}
