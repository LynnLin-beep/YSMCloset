// Command ysmcloset-worker 是独立解析入口。
//
// 约束（设计稿 §7.1、api/worker-protocol.md）：
//   - 不监听任何网络端口，不访问数据库，不接收任意目标路径。
//   - 控制消息走 stdin/stdout 单行 JSON；日志只走 stderr。
//   - 只处理主进程给的快照句柄与专用暂存目录，输出路径由 formats 层逐条校验。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/LynnLin-beep/YSMCloset/internal/formats"
	"github.com/LynnLin-beep/YSMCloset/internal/platform"
)

// maxRequestBytes 是单条请求上限（主进程只会发很小的控制消息）。
const maxRequestBytes = 4 << 20

func main() {
	// 隔离自检子进程分支：必须以最先执行的方式处理（见 internal/platform）。
	platform.MaybeRunIsolationProbe()
	os.Exit(run(context.Background(), os.Stdin, os.Stdout, os.Stderr))
}

// run 处理 stdin 上的每一行请求并写一行响应；便于在进程内测试。
func run(ctx context.Context, in io.Reader, out, errw io.Writer) int {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64<<10), maxRequestBytes)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 1
		}
		var req formats.Request
		if err := json.Unmarshal(line, &req); err != nil {
			writeResponse(out, errw, formats.Response{
				ProtocolVersion: formats.ProtocolVersion,
				Status:          "error",
				Error: &formats.ErrorPayload{
					Class:   string(formats.ClassCorrupt),
					Code:    formats.CodeWorkerMalformed,
					Message: "request is not valid json",
				},
			})
			continue
		}
		fmt.Fprintf(errw, "ysmcloset-worker: operation=%s request=%s\n", req.Operation, req.RequestID)
		writeResponse(out, errw, formats.ServeWorker(ctx, req))
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(errw, "ysmcloset-worker: stdin error: %v\n", err)
		return 1
	}
	return 0
}

// writeResponse 写一行 JSON 到 stdout；编码失败只记日志（不污染 stdout）。
func writeResponse(out, errw io.Writer, resp formats.Response) {
	line, err := formats.EncodeLine(resp)
	if err != nil {
		fmt.Fprintf(errw, "ysmcloset-worker: cannot encode response: %v\n", err)
		return
	}
	if _, err := out.Write(append(line, '\n')); err != nil {
		fmt.Fprintf(errw, "ysmcloset-worker: cannot write response: %v\n", err)
	}
}
