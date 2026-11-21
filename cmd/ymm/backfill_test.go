package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/ingest"
)

// 中途失败时统计只能算"部分结果"，而且未提交的批次已经回滚：
// 因此必须打到 stderr 并显式标注，stdout 保持"只有成功才有统计"的口径，
// 否则脚本会把半截输出当成"回填完成"。
func TestPrintBackfillResultMarksPartialOnFailure(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 7, Assigned: 6, Failed: 1, Duration: 3 * time.Millisecond}

	var out bytes.Buffer
	printBackfillResult(&out, res, false, false, "回填中断（失败批次已回滚，统计为部分结果）")
	got := out.String()
	if !strings.Contains(got, "回填中断") || !strings.Contains(got, "部分结果") {
		t.Fatalf("输出缺少中断/部分结果标注：%q", got)
	}
	if !strings.Contains(got, "处理 7") || !strings.Contains(got, "失败 1") {
		t.Fatalf("输出缺少统计：%q", got)
	}
}

// 成功路径不加任何前缀（正常调用方用 stdout）。
func TestPrintBackfillResultPlainOnSuccess(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 3, Assigned: 3, Groups: 1, Duration: 2 * time.Millisecond}
	var out bytes.Buffer
	printBackfillResult(&out, res, false, false, "")
	got := out.String()
	if strings.Contains(got, "中断") || strings.Contains(got, "部分") {
		t.Fatalf("成功输出不该带中断标注：%q", got)
	}
	if !strings.HasPrefix(got, "回填完成｜已写库｜") {
		t.Fatalf("成功输出格式不对：%q", got)
	}
	if !strings.Contains(got, "写入归属 3") || !strings.Contains(got, "组 1") {
		t.Fatalf("成功输出缺少统计：%q", got)
	}
}

// --json 也必须带中断标注，且是同一份统计（脚本按 JSON 解析时才不会漏掉失败状态）。
func TestPrintBackfillResultJSONKeepsPrefix(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 2, Assigned: 1, Failed: 1, Duration: time.Millisecond}
	var out bytes.Buffer
	printBackfillResult(&out, res, false, true, "回填中断（失败批次已回滚，统计为部分结果）")

	lines := strings.SplitN(strings.TrimSpace(out.String()), "\n", 2)
	if !strings.Contains(lines[0], "回填中断") {
		t.Fatalf("第一行不是中断标注：%q", lines[0])
	}
	var payload struct {
		Scanned int `json:"scanned"`
		Failed  int `json:"failed"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &payload); err != nil {
		t.Fatalf("标注之后的 JSON 解析失败：%v（原文 %q）", err, lines[1])
	}
	if payload.Scanned != 2 || payload.Failed != 1 {
		t.Fatalf("JSON 统计=%+v want scanned=2 failed=1", payload)
	}
}
