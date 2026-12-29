package formats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/platform"
)

// SandboxGate 报告是否允许启动不可信解码，以及不允许时的稳定原因码。
type SandboxGate func() (allowed bool, reason string)

// Option 配置 Registry。
type Option func(*Registry)

// Registry 是格式适配器注册表：Probe 走进程内结构化探测，Decode 走 worker 子进程。
type Registry struct {
	limits     Limits
	runner     Runner
	workerPath string
	stageRoot  string
	gate       SandboxGate
	stderrSink io.Writer
	timeout    time.Duration
	getenv     func(string) string
}

// DefaultWorkerTimeout 是单个 worker 的墙钟预算（Global Constraints：30 s）。
const DefaultWorkerTimeout = 30 * time.Second

// NewRegistry 构造格式注册表。decode 门控默认接到 platform.DecodeAllowed，
// 只有显式 `WithDecodeAllowed` 或操作员 `YSMCLOSET_UNTRUSTED_DECODE=on` 才改变。
func NewRegistry(opts ...Option) *Registry {
	r := &Registry{
		limits:  DefaultLimits(),
		timeout: DefaultWorkerTimeout,
		getenv:  os.Getenv,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.gate == nil {
		r.gate = defaultDecodeGate(r.getenv)
	}
	return r
}

// WithLimits 设置注册表级上限（单次 Decode 的 Limits 只会被收紧，不会被放宽）。
func WithLimits(l Limits) Option { return func(r *Registry) { r.limits = l.WithDefaults() } }

// WithWorkerPath 指定 worker 可执行文件路径。
func WithWorkerPath(p string) Option { return func(r *Registry) { r.workerPath = p } }

// WithStageRoot 指定解码暂存区根目录（必须与发布缓存同卷）。
func WithStageRoot(dir string) Option { return func(r *Registry) { r.stageRoot = dir } }

// WithRunner 注入 worker 运行器（测试用进程内实现；生产用 ProcessRunner）。
func WithRunner(runner Runner) Option { return func(r *Registry) { r.runner = runner } }

// WithStderrSink 设置 worker stderr 日志落点。
func WithStderrSink(w io.Writer) Option { return func(r *Registry) { r.stderrSink = w } }

// WithWorkerTimeout 覆盖 worker 墙钟预算。
func WithWorkerTimeout(d time.Duration) Option { return func(r *Registry) { r.timeout = d } }

// WithDecodeAllowed 覆盖沙箱门控（测试或 `ysmcloset doctor` 探查用）。
func WithDecodeAllowed(gate func() (bool, string)) Option {
	return func(r *Registry) { r.gate = gate }
}

// WithEnv 注入环境变量读取函数（测试用）。
func WithEnv(getenv func(string) string) Option {
	return func(r *Registry) { r.getenv = getenv }
}

// defaultDecodeGate 是产品门控的唯一来源：platform.DecodeAllowed。
//
// 操作员显式 `YSMCLOSET_UNTRUSTED_DECODE=on` 时放行并留下告警原因（沙箱未经验证）。
func defaultDecodeGate(getenv func(string) string) SandboxGate {
	return func() (bool, string) {
		allowed, reason := platform.DecodeAllowed(platform.Probe())
		if allowed {
			return true, ""
		}
		if getenv != nil {
			switch strings.ToLower(strings.TrimSpace(getenv(EnvUntrustedDecode))) {
			case "on", "1", "true":
				return true, "operator override: " + EnvUntrustedDecode + "=on (sandbox NOT verified)"
			}
		}
		if reason == "" {
			reason = platform.UntrustedDecodeReason
		}
		return false, reason
	}
}

// DecodeAllowed 报告当前是否可以启动不可信解码。
func (r *Registry) DecodeAllowed() (bool, string) {
	if r.gate == nil {
		return false, platform.UntrustedDecodeReason
	}
	return r.gate()
}

// Limits 返回注册表级上限。
func (r *Registry) Limits() Limits { return r.limits }

// Probe 只做结构化探测：不启动 worker，不写盘。
func (r *Registry) Probe(ctx context.Context, src BoundedSource) (FormatMatch, error) {
	return ProbeSource(ctx, src, r.limits)
}

// Decode 通过 worker 子进程解码，并逐条复核输出。
//
// 门控关闭时返回带 UNTRUSTED_DECODE_DISABLED 诊断的结果与 ErrDecodeDisabled 类错误：
// 调用方仍可登记 match 与 indexed=ok（设计稿 §5.3、§9 M0 验收）。
func (r *Registry) Decode(ctx context.Context, snap SourceSnapshot, lim Limits) (DecodeResult, error) {
	lim = clampLimits(lim.WithDefaults(), r.limits)

	if allowed, reason := r.DecodeAllowed(); !allowed {
		result := DecodeResult{
			Capabilities: domain.CapabilitySet{
				Indexed: domain.CapabilityOK,
				Static:  domain.CapabilityUnavailable,
				Wheel:   domain.CapabilityUnavailable,
			},
			Diagnostics: []domain.Diagnostic{{
				Code:    CodeUntrustedDecodeDisabled,
				Message: reason,
			}},
		}
		// probe 仍然可用：索引路径不受门控影响。
		if m, probeErr := ProbeSource(ctx, NewSnapshotSource(snap), lim); probeErr == nil {
			result.Match = m
		}
		return result, &CodeError{Class: ClassDenied, Code: CodeUntrustedDecodeDisabled, Message: reason}
	}
	return r.decode(ctx, snap, lim, nil)
}

// decode 是 Decode / DecodeTrusted 共同执行的解码主体。
//
// extraDiags 会在成功时并入结果诊断（例如可信根解码的「无沙箱」风险提示），
// 保证风险不会因为走担保路径而消失。
func (r *Registry) decode(ctx context.Context, snap SourceSnapshot, lim Limits, extraDiags []domain.Diagnostic) (DecodeResult, error) {
	if err := ctx.Err(); err != nil {
		return DecodeResult{}, err
	}

	requestID, err := newRequestID()
	if err != nil {
		return DecodeResult{}, newError(ClassTransient, CodeWorkerStart, "cannot generate request id")
	}
	stageDir, err := r.newStageDir()
	if err != nil {
		return DecodeResult{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stageDir)
		}
	}()

	req := Request{
		ProtocolVersion: ProtocolVersion,
		RequestID:       requestID,
		Operation:       OperationDecode,
		SnapshotHandle:  SnapshotHandle{Path: snap.Path, Kind: string(snap.Kind)},
		Limits:          lim,
		OutputDir:       stageDir,
	}
	payload, err := EncodeLine(req)
	if err != nil {
		return DecodeResult{}, newError(ClassTransient, CodeWorkerStart, "cannot encode worker request")
	}

	runner := r.runner
	if runner == nil {
		exe, lookErr := r.resolveWorker()
		if lookErr != nil {
			return DecodeResult{}, lookErr
		}
		runner = &ProcessRunner{
			WorkerPath: exe,
			MaxStdout:  lim.MaxOutputBytes,
			StderrSink: r.stderrSink,
			ExtraEnv:   []string{"TMPDIR=" + stageDir},
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	stdout, _, runErr := runner.Run(runCtx, payload)
	if runErr != nil {
		return DecodeResult{}, runErr
	}

	resp, err := DecodeResponse(stdout, requestID)
	if err != nil {
		return DecodeResult{}, err
	}
	if resp.Status == "error" {
		return DecodeResult{}, ErrorFromPayload(resp.Error)
	}
	if resp.Format == nil {
		return DecodeResult{}, newError(ClassCorrupt, CodeWorkerMalformed, "worker response lacks format")
	}

	resources, model, err := verifyWorkerOutput(ctx, stageDir, resp, lim)
	if err != nil {
		return DecodeResult{}, err
	}

	caps := domain.CapabilitySet{
		Indexed: domain.CapabilityOK,
		Static:  domain.CapabilityUnavailable,
		Wheel:   domain.CapabilityUnavailable,
	}
	if resp.Capabilities != nil {
		caps = sanitizeCapabilities(*resp.Capabilities)
	}
	cleanup = false
	diags := resp.Diagnostics
	if len(extraDiags) > 0 {
		diags = append(append([]domain.Diagnostic{}, diags...), extraDiags...)
	}
	return DecodeResult{
		Match:        resp.Format.Match(),
		Capabilities: caps,
		Model:        model,
		Resources:    resources,
		Diagnostics:  diags,
		StageDir:     stageDir,
	}, nil
}

// resolveWorker 解析 worker 可执行文件：显式路径 → 环境变量 → PATH。
func (r *Registry) resolveWorker() (string, error) {
	if r.workerPath != "" {
		return r.workerPath, nil
	}
	if v := strings.TrimSpace(r.getenv("YSMCLOSET_WORKER_PATH")); v != "" {
		return v, nil
	}
	if p, err := exec.LookPath("ysmcloset-worker"); err == nil {
		return p, nil
	}
	return "", newError(ClassTransient, CodeWorkerStart, "ysmcloset-worker binary not found (set YSMCLOSET_WORKER_PATH)")
}

// newStageDir 建立本次解码专用暂存目录。
func (r *Registry) newStageDir() (string, error) {
	root := r.stageRoot
	if root == "" {
		root = os.TempDir()
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", newError(ClassTransient, CodeWorkerStart, "cannot create stage root")
	}
	dir, err := os.MkdirTemp(root, "ysmcloset-decode-")
	if err != nil {
		return "", newError(ClassTransient, CodeWorkerStart, "cannot create stage directory")
	}
	return dir, nil
}

// clampLimits 让单次请求的上限不超过注册表上限（失败关闭）。
func clampLimits(lim, cap Limits) Limits {
	minInt := func(a, b int) int {
		if a < b {
			return a
		}
		return b
	}
	minI64 := func(a, b int64) int64 {
		if a < b {
			return a
		}
		return b
	}
	lim.MaxDepth = minInt(lim.MaxDepth, cap.MaxDepth)
	lim.MaxZipEntries = minInt(lim.MaxZipEntries, cap.MaxZipEntries)
	lim.MaxArchiveBytes = minI64(lim.MaxArchiveBytes, cap.MaxArchiveBytes)
	lim.MaxExtractBytes = minI64(lim.MaxExtractBytes, cap.MaxExtractBytes)
	lim.MaxEntryBytes = minI64(lim.MaxEntryBytes, cap.MaxEntryBytes)
	lim.MaxTextureEdge = minInt(lim.MaxTextureEdge, cap.MaxTextureEdge)
	lim.MaxTexturePixels = minI64(lim.MaxTexturePixels, cap.MaxTexturePixels)
	lim.MaxBones = minInt(lim.MaxBones, cap.MaxBones)
	lim.MaxOutputBytes = minI64(lim.MaxOutputBytes, cap.MaxOutputBytes)
	return lim
}

// verifyWorkerOutput 按实际字节复核 worker 声明：路径、长度、sha256、未声明文件。
func verifyWorkerOutput(ctx context.Context, stageDir string, resp *Response, lim Limits) ([]Resource, *RawModel, error) {
	if resp.Manifest == nil {
		return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker response lacks manifest")
	}
	declared := make(map[string]ResourcePayload, len(resp.Manifest.Resources))
	var (
		resources []Resource
		total     int64
		model     *RawModel
	)
	for _, item := range resp.Manifest.Resources {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		rel, err := safeRelPath(item.RelPath)
		if err != nil {
			return nil, nil, &CodeError{Class: ClassCorrupt, Code: CodeWorkerPathEscape,
				Message: "worker declared an unsafe output path"}
		}
		if item.Kind != ResourceKindTexture && item.Kind != ResourceKindModel {
			return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker declared unknown resource kind %q", item.Kind)
		}
		if _, dup := declared[rel]; dup {
			return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker declared a duplicate resource path")
		}
		declared[rel] = item

		abs := filepath.Join(stageDir, filepath.FromSlash(rel))
		if !withinDir(stageDir, abs) {
			return nil, nil, newError(ClassCorrupt, CodeWorkerPathEscape, "worker output path escapes the stage directory")
		}
		info, statErr := os.Lstat(abs)
		if statErr != nil {
			return nil, nil, newError(ClassCorrupt, CodeWorkerMissingFile, "declared resource %q is missing", rel)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, nil, newError(ClassCorrupt, CodeWorkerPathEscape, "declared resource %q is a symlink", rel)
		}
		if !info.Mode().IsRegular() {
			return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "declared resource %q is not a regular file", rel)
		}
		if info.Size() != item.SizeBytes {
			return nil, nil, newError(ClassCorrupt, CodeWorkerSizeMismatch,
				"declared size %d, actual %d for %q", item.SizeBytes, info.Size(), rel)
		}
		digest, hashErr := hashFile(abs)
		if hashErr != nil {
			return nil, nil, newError(ClassCorrupt, CodeWorkerMissingFile, "cannot hash resource %q", rel)
		}
		if !strings.EqualFold(digest, item.SHA256) {
			return nil, nil, newError(ClassCorrupt, CodeWorkerDigestMismatch,
				"sha256 mismatch for %q", rel)
		}
		total += info.Size()
		if total > lim.MaxOutputBytes {
			return nil, nil, newError(ClassQuota, CodeWorkerStdoutLimit, "worker output exceeds %d bytes", lim.MaxOutputBytes)
		}
		resources = append(resources, Resource{
			ID:        item.ID,
			Kind:      item.Kind,
			MediaType: item.MediaType,
			RelPath:   rel,
			SizeBytes: info.Size(),
			SHA256:    digest,
			AbsPath:   abs,
		})
		if item.Kind == ResourceKindModel {
			raw, readErr := os.ReadFile(abs)
			if readErr != nil {
				return nil, nil, newError(ClassCorrupt, CodeWorkerMissingFile, "cannot read model payload")
			}
			var m RawModel
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "model payload is not valid json")
			}
			model = &m
		}
	}

	// 未声明的文件一律视为越权写出。
	walkErr := filepath.WalkDir(stageDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(stageDir, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			return newError(ClassCorrupt, CodeWorkerPathEscape, "worker created a symlink in the stage directory")
		}
		if _, ok := declared[rel]; !ok {
			return newError(ClassCorrupt, CodeWorkerUndeclaredFile, "worker wrote an undeclared file")
		}
		return nil
	})
	if walkErr != nil {
		var ce *CodeError
		if errors.As(walkErr, &ce) {
			return nil, nil, walkErr
		}
		return nil, nil, newError(ClassTransient, CodeWorkerMissingFile, "cannot inspect stage directory")
	}

	if model == nil {
		return nil, nil, newError(ClassCorrupt, CodeWorkerMalformed, "worker produced no model payload")
	}
	if err := verifyModelResources(model, declared); err != nil {
		return nil, nil, err
	}
	return resources, model, nil
}

// verifyModelResources 交叉核对中间模型里的纹理与 manifest 声明一致。
func verifyModelResources(model *RawModel, declared map[string]ResourcePayload) error {
	for _, tex := range model.Textures {
		rel, err := safeRelPath(tex.RelPath)
		if err != nil {
			return newError(ClassCorrupt, CodeWorkerPathEscape, "model texture path is unsafe")
		}
		item, ok := declared[rel]
		if !ok || item.Kind != ResourceKindTexture {
			return newError(ClassCorrupt, CodeWorkerMalformed, "model references an undeclared texture")
		}
		if !strings.EqualFold(item.SHA256, tex.SHA256) || item.SizeBytes != tex.SizeBytes {
			return newError(ClassCorrupt, CodeWorkerDigestMismatch, "model texture metadata disagrees with manifest")
		}
	}
	return nil
}

// withinDir 报告 abs 是否在 dir 内（按路径段判断，不做字符串前缀匹配）。
func withinDir(dir, abs string) bool {
	rel, err := filepath.Rel(dir, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
