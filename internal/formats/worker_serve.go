package formats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ServeWorker 执行一条 worker 协议请求并返回响应。
//
// 这是 worker 侧的唯一实现：`cmd/ysmcloset-worker` 只是它的 stdin/stdout 薄壳，
// 测试可以用同一实现做进程内 Runner，从而覆盖主进程的协议编排与复核逻辑。
func ServeWorker(ctx context.Context, req Request) Response {
	resp := Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID}
	if req.ProtocolVersion != ProtocolVersion {
		return workerError(resp, newError(ClassCorrupt, CodeWorkerProtocolMismatch,
			"unsupported protocol version %d", req.ProtocolVersion))
	}
	snap := SourceSnapshot{
		Path: req.SnapshotHandle.Path,
		Kind: domain.FileKind(req.SnapshotHandle.Kind),
	}
	lim := req.Limits.WithDefaults()

	switch req.Operation {
	case OperationProbe:
		match, err := ProbeSource(ctx, NewSnapshotSource(snap), lim)
		if err != nil {
			return workerError(resp, err)
		}
		caps := domain.CapabilitySet{
			Indexed: domain.CapabilityOK,
			Static:  domain.CapabilityUnavailable,
			Wheel:   domain.CapabilityUnavailable,
		}
		resp.Status = "ok"
		resp.Format = ptrFormatPayload(match)
		resp.Capabilities = &caps
		return resp
	case OperationDecode:
		return serveDecode(ctx, resp, snap, req, lim)
	default:
		return workerError(resp, newError(ClassUnsupported, CodeUnrecognizedContainer,
			"unknown operation %q", req.Operation))
	}
}

func serveDecode(ctx context.Context, resp Response, snap SourceSnapshot, req Request, lim Limits) Response {
	if err := validateOutputDir(req.OutputDir); err != nil {
		return workerError(resp, err)
	}
	model, err := LoadModel(ctx, snap, lim)
	if err != nil {
		return workerError(resp, err)
	}
	resources, err := writeModelOutputs(req.OutputDir, model, lim)
	if err != nil {
		return workerError(resp, err)
	}
	caps := sanitizeCapabilities(model.Capabilities)
	resp.Status = "ok"
	resp.Format = ptrFormatPayload(model.Match)
	resp.Capabilities = &caps
	resp.Manifest = &ManifestPayload{Resources: resources}
	resp.Diagnostics = model.Diagnostics
	return resp
}

// validateOutputDir 只接受主进程给出的绝对目录。
func validateOutputDir(dir string) error {
	if dir == "" {
		return newError(ClassCorrupt, CodeWorkerPathEscape, "outputDir is required for decode")
	}
	if !filepath.IsAbs(dir) {
		return newError(ClassCorrupt, CodeWorkerPathEscape, "outputDir must be absolute")
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return newError(ClassCorrupt, CodeWorkerPathEscape, "outputDir does not exist")
	}
	return nil
}

// writeModelOutputs 把纹理与中间模型写入 outputDir，并返回资源清单。
// 清单只含逻辑 ID、相对路径、类型、长度、摘要（协议不变量 3）。
func writeModelOutputs(outputDir string, model *RawModel, lim Limits) ([]ResourcePayload, error) {
	var (
		out   []ResourcePayload
		total int64
	)
	resDir := filepath.Join(outputDir, "res")
	if err := os.MkdirAll(resDir, 0o700); err != nil {
		return nil, newError(ClassTransient, CodeWorkerStart, "cannot create resource directory")
	}
	for i := range model.Textures {
		tex := &model.Textures[i]
		ext := ".png"
		if tex.MediaType == "image/jpeg" {
			ext = ".jpg"
		}
		rel, err := safeRelPath("res/" + tex.ID + ext)
		if err != nil {
			return nil, err
		}
		if err := writeStageFile(outputDir, rel, tex.Data); err != nil {
			return nil, err
		}
		tex.RelPath = rel
		tex.SizeBytes = int64(len(tex.Data))
		total += tex.SizeBytes
		out = append(out, ResourcePayload{
			ID:        tex.ID,
			Kind:      ResourceKindTexture,
			MediaType: tex.MediaType,
			RelPath:   rel,
			SizeBytes: tex.SizeBytes,
			SHA256:    tex.SHA256,
		})
	}

	payload, err := EncodeLine(model)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeWorkerMalformed, "cannot encode model payload")
	}
	sum, err := hashBytes(payload)
	if err != nil {
		return nil, newError(ClassTransient, CodeWorkerStart, "cannot hash model payload")
	}
	if err := writeStageFile(outputDir, "model.json", payload); err != nil {
		return nil, err
	}
	total += int64(len(payload))
	if total > lim.MaxOutputBytes {
		return nil, newError(ClassQuota, CodeWorkerStdoutLimit,
			"decoded output exceeds %d bytes", lim.MaxOutputBytes)
	}
	out = append(out, ResourcePayload{
		ID:        "model",
		Kind:      ResourceKindModel,
		MediaType: "application/json",
		RelPath:   "model.json",
		SizeBytes: int64(len(payload)),
		SHA256:    sum,
	})
	return out, nil
}

// writeStageFile 只允许写到 outputDir 内部；路径本身必须已通过 safeRelPath。
func writeStageFile(outputDir, rel string, body []byte) error {
	clean, err := safeRelPath(rel)
	if err != nil {
		return err
	}
	abs := filepath.Join(outputDir, filepath.FromSlash(clean))
	if !withinDir(outputDir, abs) {
		return newError(ClassCorrupt, CodeWorkerPathEscape, "output path escapes the stage directory")
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return newError(ClassTransient, CodeWorkerStart, "cannot create output directory")
	}
	if err := os.WriteFile(abs, body, 0o600); err != nil {
		return newError(ClassTransient, CodeWorkerStart, "cannot write output file")
	}
	return nil
}

// workerError 把内部错误转成协议错误响应。
func workerError(resp Response, err error) Response {
	class := ErrorClassOf(err)
	code := ErrorCode(err)
	if code == "" {
		code = CodeWorkerMalformed
	}
	message := ""
	var ce *CodeError
	if errors.As(err, &ce) {
		message = ce.Message
	}
	resp.Status = "error"
	resp.Error = &ErrorPayload{Class: string(class), Code: code, Message: message}
	return resp
}

func ptrFormatPayload(m FormatMatch) *FormatPayload {
	p := FormatPayloadOf(m)
	return &p
}

func hashBytes(b []byte) (string, error) {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
