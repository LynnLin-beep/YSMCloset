package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/ingest"
)

// backfillStats 是 --json 输出的形状（脚本按它解析，字段名即契约）。
type backfillStats struct {
	DryRun      bool  `json:"dryRun"`
	Scanned     int   `json:"scanned"`
	Assigned    int   `json:"assigned"`
	Detached    int   `json:"detached"`
	Groups      int   `json:"groups"`
	Skipped     int   `json:"skipped"`
	Failed      int   `json:"failed"`
	DurationMS  int64 `json:"durationMs"`
	Interrupted bool  `json:"interrupted"`
}

// 成功路径：统计打 stdout，且不出现任何"中断/部分"措辞（措辞会误导运维以为是半截结果）。
func TestReportBackfillSuccessPlain(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 3, Assigned: 3, Groups: 1, Duration: 2 * time.Millisecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, false, nil)

	if stderr.Len() != 0 {
		t.Fatalf("成功时不该写 stderr：%q", stderr.String())
	}
	got := stdout.String()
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

// 中断（非 --json）：stdout 必须为空，stderr 里既有"中断/部分结果"的说明，标题也改成
// "回填统计（部分）"——原来的"回填完成"会和中断说明同时出现，自相矛盾。
func TestReportBackfillInterruptedKeepsStdoutEmpty(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 7, Assigned: 6, Failed: 1, Duration: 3 * time.Millisecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, false, errors.New("tx failed"))

	if stdout.Len() != 0 {
		t.Fatalf("中断时 stdout 必须为空（脚本会把半截统计当完成）：%q", stdout.String())
	}
	got := stderr.String()
	if !strings.Contains(got, "回填中断") || !strings.Contains(got, "部分结果") {
		t.Fatalf("stderr 缺少中断/部分结果标注：%q", got)
	}
	if !strings.Contains(got, "回填统计（部分）") {
		t.Fatalf("中断路径的统计标题应为「回填统计（部分）」：%q", got)
	}
	if strings.Contains(got, "回填完成") {
		t.Fatalf("中断路径不得出现「回填完成」：%q", got)
	}
	if !strings.Contains(got, "处理 7") || !strings.Contains(got, "失败 1") {
		t.Fatalf("stderr 缺少统计：%q", got)
	}
}

// 中断 + --json：stderr 必须是**一条** JSON（前缀行只在非 --json 时输出），
// 且 interrupted=true——脚本没有第二个地方能知道这次没跑完。
func TestReportBackfillInterruptedJSONIsSingleDocument(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 2, Assigned: 1, Failed: 1, Duration: time.Millisecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, true, errors.New("tx failed"))

	if stdout.Len() != 0 {
		t.Fatalf("中断时 stdout 必须为空：%q", stdout.String())
	}
	raw := strings.TrimSpace(stderr.String())
	if strings.Contains(raw, "回填中断") {
		t.Fatalf("--json 时不该输出中文前缀行（会破坏单条 JSON）：%q", raw)
	}
	var payload backfillStats
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("stderr 不是单条 JSON：%v（原文 %q）", err, raw)
	}
	if !payload.Interrupted {
		t.Fatalf("中断的 JSON 必须带 interrupted=true：%s", raw)
	}
	if payload.Scanned != 2 || payload.Failed != 1 {
		t.Fatalf("JSON 统计=%+v want scanned=2 failed=1", payload)
	}
}

// 成功 + --json：stdout 单条 JSON，interrupted=false，且 dryRun/durationMs 都在
// （运维文档就是按这几个字段写脚本的，字段消失等于文档失效）。
func TestReportBackfillSuccessJSON(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 4, Assigned: 4, Groups: 2, Duration: 1500 * time.Microsecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, true, true, nil)

	if stderr.Len() != 0 {
		t.Fatalf("成功时不该写 stderr：%q", stderr.String())
	}
	var payload backfillStats
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
		t.Fatalf("stdout 不是单条 JSON：%v（原文 %q）", err, stdout.String())
	}
	if payload.Interrupted {
		t.Fatalf("成功路径 interrupted 必须为 false：%+v", payload)
	}
	if !payload.DryRun {
		t.Fatalf("--dry-run 必须体现在 JSON 的 dryRun 字段：%+v", payload)
	}
	if payload.DurationMS != 1 {
		t.Fatalf("durationMs = %d, want 1（1.5ms 向下取整）", payload.DurationMS)
	}
	if payload.Groups != 2 || payload.Scanned != 4 {
		t.Fatalf("JSON 统计=%+v want groups=2 scanned=4", payload)
	}
	// 键必须真的存在（不能只靠零值蒙混）：直接查原始文本。
	for _, key := range []string{`"dryRun"`, `"durationMs"`, `"interrupted"`} {
		if !strings.Contains(stdout.String(), key) {
			t.Fatalf("JSON 缺少字段 %s：%s", key, stdout.String())
		}
	}
}
