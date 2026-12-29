package formats

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ProtocolVersion 是 worker 协议版本（api/worker-protocol.md，冻结）。
const ProtocolVersion = 1

// Worker 操作名。
const (
	OperationProbe  = "probe"
	OperationDecode = "decode"
)

// EnvUntrustedDecode 是操作员显式开关：只有 `on` 才在沙箱门控拒绝时仍允许解码。
const EnvUntrustedDecode = "YSMCLOSET_UNTRUSTED_DECODE"

// SnapshotHandle 指向只读输入快照。路径由主进程构造并受信。
type SnapshotHandle struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Request 是 worker 请求（单行 JSON）。
type Request struct {
	ProtocolVersion int            `json:"protocolVersion"`
	RequestID       string         `json:"requestId"`
	Operation       string         `json:"operation"`
	SnapshotHandle  SnapshotHandle `json:"snapshotHandle"`
	Limits          Limits         `json:"limits"`
	OutputDir       string         `json:"outputDir,omitempty"`
}

// FormatPayload 是协议中的 format 字段；Version 为 nil 表示版本未知。
type FormatPayload struct {
	Family        string     `json:"family"`
	Version       *string    `json:"version"`
	VersionBucket *string    `json:"versionBucket"`
	Confidence    float64    `json:"confidence"`
	Evidence      []Evidence `json:"evidence,omitempty"`
}

// Payload 把探测结果转为协议结构。
func FormatPayloadOf(m FormatMatch) FormatPayload {
	p := FormatPayload{Family: string(m.Family), Confidence: m.Confidence, Evidence: m.Evidence}
	if m.Version != "" {
		v := m.Version
		p.Version = &v
	}
	if m.VersionBucket != "" {
		b := m.VersionBucket
		p.VersionBucket = &b
	}
	return p
}

// Match 把协议结构转回领域结构。
func (p FormatPayload) Match() FormatMatch {
	m := FormatMatch{Family: Family(p.Family), Confidence: p.Confidence, Evidence: p.Evidence}
	if p.Version != nil {
		m.Version = *p.Version
	}
	if p.VersionBucket != nil {
		m.VersionBucket = *p.VersionBucket
	}
	if m.Family == "" || !validFamily(m.Family) {
		m.Family = FamilyUnknown
	}
	return m
}

func validFamily(f Family) bool {
	switch f {
	case FamilyPlainDir, FamilyPlainZip, FamilyYSM, FamilyUnknown:
		return true
	}
	return false
}

// ResourcePayload 是 manifest 中的一条资源（只含逻辑信息与相对路径）。
type ResourcePayload struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	MediaType string `json:"mediaType"`
	RelPath   string `json:"relPath"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

// ManifestPayload 是资源清单。
type ManifestPayload struct {
	Resources []ResourcePayload `json:"resources"`
}

// ErrorPayload 是失败响应。
type ErrorPayload struct {
	Class   string `json:"class"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Response 是 worker 响应（单行 JSON）。
type Response struct {
	ProtocolVersion int                   `json:"protocolVersion"`
	RequestID       string                `json:"requestId"`
	Status          string                `json:"status"`
	Format          *FormatPayload        `json:"format,omitempty"`
	Capabilities    *domain.CapabilitySet `json:"capabilities,omitempty"`
	Manifest        *ManifestPayload      `json:"manifest,omitempty"`
	Diagnostics     []domain.Diagnostic   `json:"diagnostics,omitempty"`
	Error           *ErrorPayload         `json:"error,omitempty"`
}

// Runner 执行一次 worker 请求并返回 stdout/stderr 字节。
// 生产实现是子进程（ProcessRunner）；测试可注入进程内实现以覆盖协议编排。
type Runner interface {
	Run(ctx context.Context, requestJSON []byte) (stdout, stderr []byte, err error)
}

// ProcessRunner 通过 `exec.CommandContext` 启动 worker 子进程：
// stdin/stdout 走单行 JSON，stderr 只作日志；stdout 有上限，超时终止整棵进程树。
type ProcessRunner struct {
	WorkerPath string
	MaxStdout  int64
	MaxStderr  int64
	// ExtraEnv 是附加环境变量（例如 TMPDIR 指向暂存区）。
	ExtraEnv []string
	// StderrSink 接收 stderr 日志（可为 nil）。
	StderrSink io.Writer
}

// NewProcessRunner 构造默认（8 MiB stdout / 64 KiB stderr 日志）的进程运行器。
func NewProcessRunner(workerPath string) *ProcessRunner {
	return &ProcessRunner{
		WorkerPath: workerPath,
		MaxStdout:  8 << 20,
		MaxStderr:  64 << 10,
	}
}

// Run 实现 Runner。错误分类：
//   - 超时：WORKER_TIMEOUT（transient）
//   - stdout 超限：WORKER_STDOUT_LIMIT（quota）
//   - 无法启动：WORKER_START_FAILED（transient）
//   - 非零退出：WORKER_EXIT（transient）
func (p *ProcessRunner) Run(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
	exe := p.WorkerPath
	if exe == "" {
		return nil, nil, newError(ClassTransient, CodeWorkerStart, "worker path is not configured")
	}
	if _, err := os.Stat(exe); err != nil {
		return nil, nil, newError(ClassTransient, CodeWorkerStart, "worker binary is not available: %s", exe)
	}

	cmd := exec.Command(exe)
	setProcAttr(cmd)
	cmd.Env = append(os.Environ(), p.ExtraEnv...)
	cmd.Stdin = bytes.NewReader(requestJSON)

	maxStdout := p.MaxStdout
	if maxStdout <= 0 {
		maxStdout = 8 << 20
	}
	maxStderr := p.MaxStderr
	if maxStderr <= 0 {
		maxStderr = 64 << 10
	}
	outBuf := &limitedBuffer{limit: maxStdout, failOnOverflow: true}
	// stderr 仅用于诊断日志：超上限后截断丢弃但返回 nil，避免冗长日志把成功的解码变成 WORKER_EXIT。
	errBuf := &limitedBuffer{limit: maxStderr, failOnOverflow: false}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	if err := cmd.Start(); err != nil {
		return nil, nil, newError(ClassTransient, CodeWorkerStart, "cannot start worker: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var runErr error
	select {
	case <-ctx.Done():
		// 超时/取消：终止整棵进程树，再等回收。
		killTree(cmd)
		select {
		case <-waitCh:
		case <-time.After(5 * time.Second):
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			runErr = newError(ClassTransient, CodeWorkerTimeout, "worker exceeded its time budget")
		} else {
			runErr = newError(ClassTransient, CodeWorkerTimeout, "worker was canceled")
		}
	case err := <-waitCh:
		if err != nil {
			runErr = newError(ClassTransient, CodeWorkerExit, "worker exited with error: %v", err)
		}
	}

	stderr := errBuf.Bytes()
	if sink := p.StderrSink; sink != nil && len(stderr) > 0 {
		_, _ = sink.Write(stderr)
	}
	if outBuf.Overflowed() {
		return nil, stderr, newError(ClassQuota, CodeWorkerStdoutLimit,
			"worker stdout exceeded %d bytes", maxStdout)
	}
	if runErr != nil {
		return nil, stderr, runErr
	}
	return outBuf.Bytes(), stderr, nil
}

// limitedBuffer 收集最多 limit 字节，超出部分丢弃并置溢出标记。
// failOnOverflow 为 true 时返回 errStreamLimit 中止上游写入（用于 stdout 协议载荷）；
// 为 false 时静默丢弃并返回 nil（用于 stderr 诊断日志，避免打断正常子进程退出）。
type limitedBuffer struct {
	mu             sync.Mutex
	buf            bytes.Buffer
	limit          int64
	failOnOverflow bool
	overflow       bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - int64(b.buf.Len())
	if remaining <= 0 {
		b.overflow = true
		if b.failOnOverflow {
			return len(p), errStreamLimit
		}
		return len(p), nil
	}
	if int64(len(p)) > remaining {
		b.buf.Write(p[:remaining])
		b.overflow = true
		if b.failOnOverflow {
			return len(p), errStreamLimit
		}
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *limitedBuffer) Overflowed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.overflow
}

var errStreamLimit = errors.New("stream limit exceeded")

// EncodeLine 把结构编码成单行 JSON（无 HTML 转义，末尾不带换行）。
func EncodeLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// DecodeResponse 解析 worker 的单行响应，并做协议不变量校验。
func DecodeResponse(raw []byte, requestID string) (*Response, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker produced no response")
	}
	var resp Response
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		// 未知字段按协议要求忽略：退回宽松解析。
		if err2 := json.Unmarshal(trimmed, &resp); err2 != nil {
			return nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker response is not valid json")
		}
	}
	if resp.ProtocolVersion != ProtocolVersion {
		return nil, newError(ClassCorrupt, CodeWorkerProtocolMismatch,
			"worker protocolVersion %d, want %d", resp.ProtocolVersion, ProtocolVersion)
	}
	if requestID != "" && resp.RequestID != requestID {
		return nil, newError(ClassCorrupt, CodeWorkerRequestID, "worker requestId does not match the request")
	}
	switch resp.Status {
	case "ok", "error":
	default:
		return nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker status %q is not recognised", resp.Status)
	}
	return &resp, nil
}

// ErrorFromPayload 把协议错误转成带分类的 CodeError。
func ErrorFromPayload(ep *ErrorPayload) error {
	if ep == nil {
		return newError(ClassCorrupt, CodeWorkerMalformed, "worker reported error without payload")
	}
	class := ErrorClass(ep.Class)
	if !validClass(class) {
		class = ClassTransient
	}
	code := ep.Code
	if code == "" {
		code = CodeWorkerMalformed
	}
	return &CodeError{Class: class, Code: code, Message: ep.Message}
}

func validClass(class ErrorClass) bool {
	switch class {
	case ClassTransient, ClassUnsupported, ClassCorrupt, ClassQuota, ClassDenied:
		return true
	}
	return false
}

// newRequestID 生成不透明请求 ID。
func newRequestID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "req_" + hex.EncodeToString(b[:]), nil
}

// CapabilityStatusOf 把字符串转成领域能力值；非法值按 unavailable 处理（失败关闭）。
func CapabilityStatusOf(s string) domain.CapabilityStatus {
	switch domain.CapabilityStatus(s) {
	case domain.CapabilityOK:
		return domain.CapabilityOK
	case domain.CapabilityPartial:
		return domain.CapabilityPartial
	}
	return domain.CapabilityUnavailable
}

// sanitizeCapabilities 只接受协议定义的取值。
func sanitizeCapabilities(c domain.CapabilitySet) domain.CapabilitySet {
	return domain.CapabilitySet{
		Indexed: CapabilityStatusOf(string(c.Indexed)),
		Static:  CapabilityStatusOf(string(c.Static)),
		Wheel:   CapabilityStatusOf(string(c.Wheel)),
	}
}

// truncate 把过长字符串按 UTF-8 字符数裁到 n，避免截断多字节中文或诊断污染日志。
func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}
