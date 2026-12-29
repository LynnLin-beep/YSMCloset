package formats

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// 子进程辅助模式：同一个测试二进制充当 worker（不依赖额外构建产物）。
const (
	helperEnv     = "GO_YMM_WORKER_HELPER"
	helperModeEnv = "GO_YMM_HELPER_MODE"
)

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		runHelperWorker()
		return
	}
	os.Exit(m.Run())
}

// runHelperWorker 读取一行请求并按 helperModeEnv 产生行为。
func runHelperWorker() {
	var req Request
	dec := json.NewDecoder(os.Stdin)
	_ = dec.Decode(&req)
	switch os.Getenv(helperModeEnv) {
	case "ok":
		resp := Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, Status: "ok"}
		out, _ := EncodeLine(resp)
		os.Stdout.Write(out)
	case "stderr":
		os.Stderr.WriteString("worker log line\n")
		resp := Response{ProtocolVersion: ProtocolVersion, RequestID: req.RequestID, Status: "ok"}
		out, _ := EncodeLine(resp)
		os.Stdout.Write(out)
	case "flood":
		os.Stdout.Write(bytes.Repeat([]byte("x"), 1<<20))
	case "sleep":
		time.Sleep(10 * time.Second)
	case "exit1":
		os.Exit(1)
	}
}

func helperRunner(t *testing.T, mode string, maxStdout int64) *ProcessRunner {
	t.Helper()
	pr := NewProcessRunner(os.Args[0])
	pr.ExtraEnv = []string{helperEnv + "=1", helperModeEnv + "=" + mode}
	if maxStdout > 0 {
		pr.MaxStdout = maxStdout
	}
	return pr
}

func TestProcessRunnerRoundTrip(t *testing.T) {
	pr := helperRunner(t, "ok", 0)
	req, err := EncodeLine(Request{ProtocolVersion: ProtocolVersion, RequestID: "req_1", Operation: OperationProbe})
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := pr.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run error = %v (stderr %q)", err, stderr)
	}
	resp, err := DecodeResponse(stdout, "req_1")
	if err != nil {
		t.Fatalf("DecodeResponse error = %v", err)
	}
	if resp.Status != "ok" {
		t.Fatalf("status = %q", resp.Status)
	}
}

func TestProcessRunnerCapturesStderr(t *testing.T) {
	var sink bytes.Buffer
	pr := helperRunner(t, "stderr", 0)
	pr.StderrSink = &sink
	if _, _, err := pr.Run(context.Background(), []byte(`{"protocolVersion":1,"requestId":"r","operation":"probe"}`)); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if !bytes.Contains(sink.Bytes(), []byte("worker log line")) {
		t.Fatalf("stderr sink = %q, want worker log captured", sink.String())
	}
}

// stdout 有上限：超限整体失败（不允许把无限输出读进内存）。
func TestProcessRunnerStdoutLimit(t *testing.T) {
	pr := helperRunner(t, "flood", 4096)
	_, _, err := pr.Run(context.Background(), []byte(`{"protocolVersion":1,"requestId":"r","operation":"probe"}`))
	if err == nil {
		t.Fatal("Run(flood) = nil error, want WORKER_STDOUT_LIMIT")
	}
	if ErrorCode(err) != CodeWorkerStdoutLimit {
		t.Fatalf("error = %v, want %s", err, CodeWorkerStdoutLimit)
	}
}

func TestProcessRunnerNonZeroExit(t *testing.T) {
	pr := helperRunner(t, "exit1", 0)
	_, _, err := pr.Run(context.Background(), []byte(`{"protocolVersion":1,"requestId":"r","operation":"probe"}`))
	if err == nil {
		t.Fatal("Run(exit1) = nil error, want WORKER_EXIT")
	}
	if ErrorCode(err) != CodeWorkerExit {
		t.Fatalf("error = %v, want %s", err, CodeWorkerExit)
	}
}

// 超时必须终止整棵进程树并快速返回（而不是等 10 秒）。
func TestProcessRunnerTimeoutKillsProcess(t *testing.T) {
	pr := helperRunner(t, "sleep", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := pr.Run(ctx, []byte(`{"protocolVersion":1,"requestId":"r","operation":"probe"}`))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run(sleep) = nil error, want WORKER_TIMEOUT")
	}
	if ErrorCode(err) != CodeWorkerTimeout {
		t.Fatalf("error = %v, want %s", err, CodeWorkerTimeout)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout took %v, want prompt termination", elapsed)
	}
}

func TestProcessRunnerMissingBinary(t *testing.T) {
	pr := NewProcessRunner("/nonexistent/ysmcloset-worker")
	_, _, err := pr.Run(context.Background(), []byte(`{}`))
	if err == nil {
		t.Fatal("Run(missing binary) = nil error")
	}
	if ErrorCode(err) != CodeWorkerStart {
		t.Fatalf("error = %v, want %s", err, CodeWorkerStart)
	}
}

// 单行 JSON 编码不允许出现换行（协议要求一行一条消息）。
func TestEncodeLineIsSingleLine(t *testing.T) {
	out, err := EncodeLine(Response{ProtocolVersion: 1, RequestID: "r", Status: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.ContainsAny(out, "\n\r") {
		t.Fatalf("EncodeLine produced multiple lines: %q", out)
	}
}

func TestDecodeResponseRejectsUnknownStatus(t *testing.T) {
	raw := []byte(`{"protocolVersion":1,"requestId":"r","status":"maybe"}`)
	if _, err := DecodeResponse(raw, "r"); err == nil {
		t.Fatal("DecodeResponse(unknown status) = nil error")
	}
}

func TestLimitedBufferAndUTF8Truncate(t *testing.T) {
	stderrBuf := &limitedBuffer{limit: 4, failOnOverflow: false}
	if n, err := stderrBuf.Write([]byte("12345678")); err != nil || n != 8 {
		t.Fatalf("stderr limitedBuffer should discard overflow without error, got n=%d err=%v", n, err)
	}
	if !stderrBuf.Overflowed() || string(stderrBuf.Bytes()) != "1234" {
		t.Fatalf("stderr limitedBuffer state unexpected: overflow=%v bytes=%q", stderrBuf.Overflowed(), stderrBuf.Bytes())
	}

	stdoutBuf := &limitedBuffer{limit: 4, failOnOverflow: true}
	if _, err := stdoutBuf.Write([]byte("12345678")); err == nil {
		t.Fatal("stdout limitedBuffer should return errStreamLimit on overflow")
	}

	got := truncate("中文模型诊断消息", 3)
	if got != "中文模…" {
		t.Fatalf("truncate UTF-8 = %q, want %q", got, "中文模…")
	}
}
