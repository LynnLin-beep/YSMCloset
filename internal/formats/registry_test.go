package formats

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// runnerFunc 让测试用进程内实现替代子进程。
type runnerFunc func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error)

func (f runnerFunc) Run(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
	return f(ctx, requestJSON)
}

// inProcessRunner 用同一份 ServeWorker 实现覆盖协议编排（生产里它是子进程）。
func inProcessRunner() Runner {
	return runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
		var req Request
		if err := json.Unmarshal(requestJSON, &req); err != nil {
			return nil, nil, err
		}
		resp := ServeWorker(ctx, req)
		out, err := EncodeLine(resp)
		return out, nil, err
	})
}

func snapshotOf(t *testing.T, dir string) SourceSnapshot {
	t.Helper()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	return SourceSnapshot{Path: dir, Kind: domain.FileDir, Digest: "sha256:fixture"}
}

// 沙箱门控关闭（M0/M1 的产品默认）：Decode 只允许 probe + 索引。
func TestDecodeDisabledByDefault(t *testing.T) {
	r := NewRegistry() // 默认门控 = platform.DecodeAllowed
	if allowed, reason := r.DecodeAllowed(); allowed {
		t.Fatalf("DecodeAllowed() = true (%q), want false in M0/M1", reason)
	}
	res, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err == nil {
		t.Fatal("Decode with gate closed = nil error, want UNTRUSTED_DECODE_DISABLED")
	}
	if !errors.Is(err, ErrDecodeDisabled) {
		t.Fatalf("error = %v, want ErrDecodeDisabled", err)
	}
	if ErrorCode(err) != CodeUntrustedDecodeDisabled {
		t.Fatalf("code = %q, want %q", ErrorCode(err), CodeUntrustedDecodeDisabled)
	}
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("class = %v, want denied", err)
	}
	if res.Capabilities.Indexed != domain.CapabilityOK {
		t.Fatalf("indexed = %q, want ok (probe still works)", res.Capabilities.Indexed)
	}
	if res.Capabilities.Static != domain.CapabilityUnavailable || res.Capabilities.Wheel != domain.CapabilityUnavailable {
		t.Fatalf("capabilities = %+v, want static/wheel unavailable", res.Capabilities)
	}
	if res.Match.Family != FamilyPlainDir {
		t.Fatalf("match = %+v, want the probe result for indexing", res.Match)
	}
	var found bool
	for _, d := range res.Diagnostics {
		if d.Code == CodeUntrustedDecodeDisabled {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics = %+v, want %s", res.Diagnostics, CodeUntrustedDecodeDisabled)
	}
}

// 操作员显式 YSMCLOSET_UNTRUSTED_DECODE=on 才放行（并留告警原因）。
func TestDecodeEnvOverrideEnables(t *testing.T) {
	stage := t.TempDir()
	r := NewRegistry(
		WithEnv(func(k string) string {
			if k == EnvUntrustedDecode {
				return "on"
			}
			return ""
		}),
		WithRunner(inProcessRunner()),
		WithStageRoot(stage),
	)
	if allowed, _ := r.DecodeAllowed(); !allowed {
		t.Fatal("DecodeAllowed() = false with YSMCLOSET_UNTRUSTED_DECODE=on")
	}
	res, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err != nil {
		t.Fatalf("Decode error = %v", err)
	}
	if res.Model == nil || len(res.Model.Bones) != 2 {
		t.Fatalf("model = %+v, want 2 bones from the synthetic fixture", res.Model)
	}
	if res.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", res.Capabilities.Static)
	}
}

func TestDecodeVerifiesWorkerOutput(t *testing.T) {
	stage := t.TempDir()
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithRunner(inProcessRunner()),
		WithStageRoot(stage),
	)
	res, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err != nil {
		t.Fatalf("Decode error = %v", err)
	}
	if res.StageDir == "" {
		t.Fatal("StageDir is empty")
	}
	if !withinDir(stage, res.StageDir) {
		t.Fatalf("StageDir %q is outside the configured stage root", res.StageDir)
	}
	if len(res.Resources) != 2 {
		t.Fatalf("resources = %+v, want model + texture", res.Resources)
	}
	var sawModel, sawTexture bool
	for _, res := range res.Resources {
		if !withinDir(stage, res.AbsPath) {
			t.Fatalf("resource %q abs path %q escaped the stage", res.RelPath, res.AbsPath)
		}
		info, statErr := os.Stat(res.AbsPath)
		if statErr != nil {
			t.Fatalf("resource %q missing: %v", res.RelPath, statErr)
		}
		if info.Size() != res.SizeBytes {
			t.Fatalf("resource %q size = %d, declared %d", res.RelPath, info.Size(), res.SizeBytes)
		}
		switch res.Kind {
		case ResourceKindModel:
			sawModel = true
		case ResourceKindTexture:
			sawTexture = true
			if res.MediaType != "image/png" {
				t.Fatalf("texture media type = %q", res.MediaType)
			}
		}
	}
	if !sawModel || !sawTexture {
		t.Fatalf("resources = %+v, want both model and texture", res.Resources)
	}
	if res.Model == nil || res.Model.Match.Family != FamilyPlainDir {
		t.Fatalf("model match = %+v, want plain_dir", res.Model)
	}
}

// worker 声明的越界输出路径：整次解码失败（不信任 worker）。
func TestDecodeRejectsWorkerPathEscape(t *testing.T) {
	stage := t.TempDir()
	escapePath := filepath.Join(stage, "escape.txt")
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithStageRoot(stage),
		WithRunner(runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
			var req Request
			if err := json.Unmarshal(requestJSON, &req); err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(escapePath, []byte("pwn"), 0o600); err != nil {
				return nil, nil, err
			}
			resp := Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				Status:          "ok",
				Format:          ptrFormat(FormatMatch{Family: FamilyPlainDir, Confidence: 0.9}),
				Manifest: &ManifestPayload{Resources: []ResourcePayload{{
					ID: "escape", Kind: ResourceKindModel, MediaType: "application/json",
					RelPath: "../escape.txt", SizeBytes: 3, SHA256: "00",
				}}},
			}
			out, err := EncodeLine(resp)
			return out, nil, err
		})),
	)
	_, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err == nil {
		t.Fatal("Decode(worker path escape) = nil error, want rejection")
	}
	if ErrorCode(err) != CodeWorkerPathEscape {
		t.Fatalf("error = %v, want %s", err, CodeWorkerPathEscape)
	}
}

func TestDecodeRejectsUndeclaredWorkerFile(t *testing.T) {
	stage := t.TempDir()
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithStageRoot(stage),
		WithRunner(runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
			var req Request
			if err := json.Unmarshal(requestJSON, &req); err != nil {
				return nil, nil, err
			}
			// 声明一个合法文件，同时偷偷多写一个未声明文件。
			modelJSON := []byte(`{"bones":[]}`)
			modelPath := filepath.Join(req.OutputDir, "model.json")
			if err := os.WriteFile(modelPath, modelJSON, 0o600); err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(filepath.Join(req.OutputDir, "extra.bin"), []byte("x"), 0o600); err != nil {
				return nil, nil, err
			}
			sum, _ := hashFile(modelPath)
			resp := Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				Status:          "ok",
				Format:          ptrFormat(FormatMatch{Family: FamilyPlainDir, Confidence: 0.9}),
				Manifest: &ManifestPayload{Resources: []ResourcePayload{{
					ID: "model", Kind: ResourceKindModel, MediaType: "application/json",
					RelPath: "model.json", SizeBytes: int64(len(modelJSON)), SHA256: sum,
				}}},
			}
			out, err := EncodeLine(resp)
			return out, nil, err
		})),
	)
	_, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err == nil {
		t.Fatal("Decode(undeclared file) = nil error, want rejection")
	}
	if ErrorCode(err) != CodeWorkerUndeclaredFile {
		t.Fatalf("error = %v, want %s", err, CodeWorkerUndeclaredFile)
	}
}

func TestDecodeRejectsDigestMismatch(t *testing.T) {
	stage := t.TempDir()
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithStageRoot(stage),
		WithRunner(runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
			var req Request
			if err := json.Unmarshal(requestJSON, &req); err != nil {
				return nil, nil, err
			}
			body := []byte(`{"bones":[]}`)
			if err := os.WriteFile(filepath.Join(req.OutputDir, "model.json"), body, 0o600); err != nil {
				return nil, nil, err
			}
			resp := Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				Status:          "ok",
				Format:          ptrFormat(FormatMatch{Family: FamilyPlainDir, Confidence: 0.9}),
				Manifest: &ManifestPayload{Resources: []ResourcePayload{{
					ID: "model", Kind: ResourceKindModel, MediaType: "application/json",
					RelPath: "model.json", SizeBytes: int64(len(body)),
					SHA256: "deadbeef",
				}}},
			}
			out, err := EncodeLine(resp)
			return out, nil, err
		})),
	)
	_, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err == nil {
		t.Fatal("Decode(digest mismatch) = nil error, want rejection")
	}
	if ErrorCode(err) != CodeWorkerDigestMismatch {
		t.Fatalf("error = %v, want %s", err, CodeWorkerDigestMismatch)
	}
}

func TestDecodeRejectsProtocolAndRequestIDMismatch(t *testing.T) {
	cases := map[string]func(req Request) Response{
		"protocol": func(req Request) Response {
			return Response{ProtocolVersion: 99, RequestID: req.RequestID, Status: "ok"}
		},
		"request id": func(req Request) Response {
			return Response{ProtocolVersion: ProtocolVersion, RequestID: "req_other", Status: "ok"}
		},
	}
	for name, build := range cases {
		r := NewRegistry(
			WithDecodeAllowed(func() (bool, string) { return true, "" }),
			WithStageRoot(t.TempDir()),
			WithRunner(runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
				var req Request
				if err := json.Unmarshal(requestJSON, &req); err != nil {
					return nil, nil, err
				}
				out, err := EncodeLine(build(req))
				return out, nil, err
			})),
		)
		_, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
		if err == nil {
			t.Fatalf("%s: Decode = nil error, want rejection", name)
		}
		switch name {
		case "protocol":
			if ErrorCode(err) != CodeWorkerProtocolMismatch {
				t.Fatalf("%s: error = %v, want %s", name, err, CodeWorkerProtocolMismatch)
			}
		case "request id":
			if ErrorCode(err) != CodeWorkerRequestID {
				t.Fatalf("%s: error = %v, want %s", name, err, CodeWorkerRequestID)
			}
		}
	}
}

// worker 报告的错误分类必须原样传出（决定是否重试）。
func TestDecodePropagatesWorkerErrorClass(t *testing.T) {
	zbomb := makeZip(t, []zipEntry{
		{name: "geometry.json", body: []byte(`{"format_version":"1.12.0"}`)},
		{name: "bomb.bin", body: make([]byte, 2<<20)},
	})
	stage := t.TempDir()
	lim := DefaultLimits()
	lim.MaxExtractBytes = 1 << 20
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithRunner(inProcessRunner()),
		WithStageRoot(stage),
	)
	_, err := r.Decode(context.Background(), SourceSnapshot{Path: zbomb, Kind: domain.FileZip}, lim)
	if err == nil {
		t.Fatal("Decode(zip bomb) = nil error, want quota rejection")
	}
	if ErrorCode(err) != CodeZipExtractLimit || !errors.Is(err, ErrQuota) {
		t.Fatalf("error = %v, want quota %s", err, CodeZipExtractLimit)
	}
	if entries, readErr := os.ReadDir(stage); readErr == nil && len(entries) != 0 {
		t.Fatalf("stage root not cleaned on failure: %v", entries)
	}
}

// 解码失败不留暂存目录（避免半成品资源被登记）。
func TestDecodeCleansStageOnFailure(t *testing.T) {
	stage := t.TempDir()
	r := NewRegistry(
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithStageRoot(stage),
		WithRunner(runnerFunc(func(ctx context.Context, requestJSON []byte) ([]byte, []byte, error) {
			var req Request
			if err := json.Unmarshal(requestJSON, &req); err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(filepath.Join(req.OutputDir, "half.bin"), []byte("x"), 0o600); err != nil {
				return nil, nil, err
			}
			resp := Response{
				ProtocolVersion: ProtocolVersion,
				RequestID:       req.RequestID,
				Status:          "error",
				Error:           &ErrorPayload{Class: string(ClassCorrupt), Code: CodeInvalidJSON, Message: "boom"},
			}
			out, err := EncodeLine(resp)
			return out, nil, err
		})),
	)
	_, err := r.Decode(context.Background(), snapshotOf(t, fixtureAlpha), DefaultLimits())
	if err == nil {
		t.Fatal("Decode(worker error) = nil error")
	}
	if ErrorCode(err) != CodeInvalidJSON {
		t.Fatalf("error = %v, want %s", err, CodeInvalidJSON)
	}
	entries, readErr := os.ReadDir(stage)
	if readErr != nil {
		t.Fatalf("read stage root: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("stage root = %v, want empty after failure", entries)
	}
}

// 单次 Decode 的上限不能超过注册表上限。
func TestDecodeClampsLimits(t *testing.T) {
	stage := t.TempDir()
	reg := NewRegistry(
		WithLimits(Limits{MaxZipEntries: 5, MaxExtractBytes: 1 << 20}),
		WithDecodeAllowed(func() (bool, string) { return true, "" }),
		WithRunner(inProcessRunner()),
		WithStageRoot(stage),
	)
	res, err := reg.Decode(context.Background(), snapshotOf(t, fixtureAlpha), Limits{MaxZipEntries: 1 << 30})
	if err != nil {
		t.Fatalf("Decode error = %v", err)
	}
	if res.Model == nil {
		t.Fatal("model is nil")
	}
}

func ptrFormat(m FormatMatch) *FormatPayload {
	p := FormatPayloadOf(m)
	return &p
}
