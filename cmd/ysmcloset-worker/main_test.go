package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

const fixtureAlpha = "../../fixtures/synthetic/plain-dir/alpha"

func requestLine(t *testing.T, req formats.Request) []byte {
	t.Helper()
	line, err := formats.EncodeLine(req)
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func runOnce(t *testing.T, reqLine []byte) formats.Response {
	t.Helper()
	var out, errw bytes.Buffer
	code := run(context.Background(), bytes.NewReader(append(reqLine, '\n')), &out, &errw)
	if code != 0 {
		t.Fatalf("run exit code = %d, want 0 (stderr: %s)", code, errw.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout = %q, want exactly one JSON line", out.String())
	}
	var resp formats.Response
	if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
		t.Fatalf("response is not json: %v (%q)", err, lines[0])
	}
	return resp
}

func TestWorkerProbe(t *testing.T) {
	resp := runOnce(t, requestLine(t, formats.Request{
		ProtocolVersion: formats.ProtocolVersion,
		RequestID:       "req_probe",
		Operation:       formats.OperationProbe,
		SnapshotHandle:  formats.SnapshotHandle{Path: fixtureAlpha, Kind: string(domain.FileDir)},
		Limits:          formats.DefaultLimits(),
	}))
	if resp.Status != "ok" {
		t.Fatalf("status = %q, error = %+v", resp.Status, resp.Error)
	}
	if resp.RequestID != "req_probe" {
		t.Fatalf("requestId = %q", resp.RequestID)
	}
	if resp.Format == nil || resp.Format.Family != string(formats.FamilyPlainDir) {
		t.Fatalf("format = %+v, want plain_dir", resp.Format)
	}
	if resp.Capabilities == nil || resp.Capabilities.Indexed != domain.CapabilityOK {
		t.Fatalf("capabilities = %+v, want indexed ok", resp.Capabilities)
	}
}

func TestWorkerDecodeWritesVerifiedOutputs(t *testing.T) {
	stage := t.TempDir()
	resp := runOnce(t, requestLine(t, formats.Request{
		ProtocolVersion: formats.ProtocolVersion,
		RequestID:       "req_decode",
		Operation:       formats.OperationDecode,
		SnapshotHandle:  formats.SnapshotHandle{Path: fixtureAlpha, Kind: string(domain.FileDir)},
		Limits:          formats.DefaultLimits(),
		OutputDir:       stage,
	}))
	if resp.Status != "ok" {
		t.Fatalf("status = %q, error = %+v", resp.Status, resp.Error)
	}
	if resp.Manifest == nil || len(resp.Manifest.Resources) != 2 {
		t.Fatalf("manifest = %+v, want model + texture", resp.Manifest)
	}
	var model *formats.RawModel
	for _, res := range resp.Manifest.Resources {
		p := filepath.Join(stage, filepath.FromSlash(res.RelPath))
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("declared resource %q not written: %v", res.RelPath, err)
		}
		if info.Size() != res.SizeBytes {
			t.Fatalf("resource %q size %d != declared %d", res.RelPath, info.Size(), res.SizeBytes)
		}
		if res.Kind == formats.ResourceKindModel {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			var m formats.RawModel
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("model payload is not json: %v", err)
			}
			model = &m
		}
	}
	if model == nil || len(model.Bones) != 2 || len(model.Cubes) != 1 {
		t.Fatalf("model = %+v, want 2 bones / 1 cube", model)
	}
	if model.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", model.Capabilities.Static)
	}
}

func TestWorkerRejectsMalformedRequest(t *testing.T) {
	resp := runOnce(t, []byte("this is not json"))
	if resp.Status != "error" || resp.Error == nil {
		t.Fatalf("response = %+v, want error", resp)
	}
	if resp.Error.Code != formats.CodeWorkerMalformed {
		t.Fatalf("code = %q, want %s", resp.Error.Code, formats.CodeWorkerMalformed)
	}
}

func TestWorkerRejectsProtocolMismatch(t *testing.T) {
	resp := runOnce(t, requestLine(t, formats.Request{
		ProtocolVersion: 99,
		RequestID:       "req_x",
		Operation:       formats.OperationProbe,
		SnapshotHandle:  formats.SnapshotHandle{Path: fixtureAlpha, Kind: string(domain.FileDir)},
	}))
	if resp.Status != "error" || resp.Error == nil {
		t.Fatalf("response = %+v, want error", resp)
	}
	if resp.Error.Code != formats.CodeWorkerProtocolMismatch {
		t.Fatalf("code = %q, want %s", resp.Error.Code, formats.CodeWorkerProtocolMismatch)
	}
}

// 路径穿越的输入不得写出任何文件（即使 snapshotHandle 指向恶意归档）。
func TestWorkerDecodeTraversalZipWritesNothing(t *testing.T) {
	stage := t.TempDir()
	zipPath := filepath.Join(t.TempDir(), "evil.zip")
	buildTraversalZip(t, zipPath)

	resp := runOnce(t, requestLine(t, formats.Request{
		ProtocolVersion: formats.ProtocolVersion,
		RequestID:       "req_evil",
		Operation:       formats.OperationDecode,
		SnapshotHandle:  formats.SnapshotHandle{Path: zipPath, Kind: string(domain.FileZip)},
		Limits:          formats.DefaultLimits(),
		OutputDir:       stage,
	}))
	if resp.Status != "error" || resp.Error == nil {
		t.Fatalf("response = %+v, want error", resp)
	}
	if resp.Error.Code != formats.CodeUnsafePath {
		t.Fatalf("code = %q, want %s", resp.Error.Code, formats.CodeUnsafePath)
	}
	entries, err := os.ReadDir(stage)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("stage = %v, want no output on rejection", entries)
	}
}

// e2e：真实子进程 + 主进程复核（覆盖 ProcessRunner 与 sandbox 门控的接线）。
func TestRegistryDecodeThroughRealWorkerProcess(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not in PATH; skipping subprocess e2e")
	}
	binDir := t.TempDir()
	bin := filepath.Join(binDir, "ysmcloset-worker")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("go build ysmcloset-worker: %v", err)
	}

	stage := t.TempDir()
	reg := formats.NewRegistry(
		formats.WithDecodeAllowed(func() (bool, string) { return true, "" }),
		formats.WithWorkerPath(bin),
		formats.WithStageRoot(stage),
	)
	res, err := reg.Decode(context.Background(), formats.SourceSnapshot{Path: fixtureAlpha, Kind: domain.FileDir}, formats.DefaultLimits())
	if err != nil {
		t.Fatalf("Registry.Decode error = %v", err)
	}
	if res.Model == nil || len(res.Model.Bones) != 2 {
		t.Fatalf("model = %+v, want 2 bones", res.Model)
	}
	if res.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", res.Capabilities.Static)
	}
	if len(res.Resources) != 2 {
		t.Fatalf("resources = %+v, want model + texture", res.Resources)
	}
	for _, r := range res.Resources {
		if !strings.Contains(r.AbsPath, filepath.Base(stage)) {
			t.Fatalf("resource path %q is not inside the stage dir", r.AbsPath)
		}
	}
}
