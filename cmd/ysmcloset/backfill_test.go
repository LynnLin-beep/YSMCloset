package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/ingest"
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

// 中断（非 --json）：人读统计仍走 stdout（标题改成「回填统计（部分）」，否则会和中断
// 自相矛盾），中断说明走 stderr。脚本不该解析人读输出，所以这里只钉"两个流各有什么"。
func TestReportBackfillInterruptedSplitsStatsAndNotice(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 7, Assigned: 6, Failed: 1, Duration: 3 * time.Millisecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, false, errors.New("tx failed"))

	got := stdout.String()
	if !strings.HasPrefix(got, "回填统计（部分）｜已写库｜") {
		t.Fatalf("中断时 stdout 应是人读统计（标题标「部分」），实际：%q", got)
	}
	if !strings.Contains(got, "处理 7") || !strings.Contains(got, "失败 1") {
		t.Fatalf("stdout 缺少统计：%q", got)
	}
	if strings.Contains(got, "回填完成") {
		t.Fatalf("中断路径不得出现「回填完成」：%q", got)
	}
	// 中断说明只在 stderr：stdout 混进说明行，等于把"标注"和"统计"又搅在一起。
	errOut := stderr.String()
	if !strings.Contains(errOut, "回填中断") || !strings.Contains(errOut, "部分结果") {
		t.Fatalf("stderr 缺少中断/部分结果标注：%q", errOut)
	}
	if strings.Contains(errOut, "｜处理") {
		t.Fatalf("统计行不该留在 stderr（人读统计只落 stdout）：%q", errOut)
	}
}

// 中断 + --json：结果 JSON 必须落 **stdout**（脚本按 `> stats.json` 拿它），
// 且 interrupted=true——脚本没有第二个地方能知道这次没跑完。
//
// 旧实现把中断的 JSON 写到 stderr，main 又往同一个流追加错误行，于是
// runbook §22 里 `2> stats.json; jq` 必然解析失败。
func TestReportBackfillInterruptedJSONGoesToStdout(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 2, Assigned: 1, Failed: 1, Duration: time.Millisecond}
	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, true, errors.New("tx failed"))

	if stderr.Len() != 0 {
		t.Fatalf("--json 中断时统计流不得写 stderr（错误行由 main 负责）：%q", stderr.String())
	}
	raw := strings.TrimSpace(stdout.String())
	if strings.Contains(raw, "回填中断") {
		t.Fatalf("--json 时不该输出中文前缀行（会破坏单条 JSON）：%q", raw)
	}
	var payload backfillStats
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("stdout 不是单条 JSON：%v（原文 %q）", err, raw)
	}
	if !payload.Interrupted {
		t.Fatalf("中断的 JSON 必须带 interrupted=true：%s", raw)
	}
	if payload.Scanned != 2 || payload.Failed != 1 {
		t.Fatalf("JSON 统计=%+v want scanned=2 failed=1", payload)
	}
}

// 进程级口径：把 reportBackfill 的输出与 main 在错误路径上写的那一行组合起来，
// 断言 runbook §22 的脚本写法真的成立——
//
//	ysmcloset backfill-groups --json >stats.json   # stdout 是一条可解析 JSON
//
// stderr 里有且只有错误行（`ysmcloset backfill-groups: <err>`，见 cmd/ysmcloset/main.go）。
// 先 output 后 error line 的顺序也只是"main 在命令返回后才写"，断言里不依赖顺序。
func TestBackfillGroupsJSONInterruptLeavesOneParsableDocumentOnStdout(t *testing.T) {
	res := ingest.BackfillResult{Scanned: 5, Assigned: 4, Failed: 1, Duration: 2 * time.Millisecond}
	runErr := errors.New("mariadb: begin: connection refused")

	var stdout, stderr bytes.Buffer
	reportBackfill(&stdout, &stderr, res, false, true, runErr)
	// main 的收尾（cmd/ysmcloset/main.go：fmt.Fprintf(os.Stderr, "ysmcloset %s: %v\n", cmd, err)）。
	// 这里照抄格式串而不是调用 main：那条路径以 os.Exit 结束，只能在真实进程里跑；
	// 但"stderr 里有且只有错误行"这条契约必须被钉住，否则 --json 的单条文档又会被掺坏。
	fmt.Fprintf(&stderr, "ysmcloset backfill-groups: %v\n", runErr)

	var payload backfillStats
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); err != nil {
		t.Fatalf("stdout 不是单条 JSON：%v（原文 %q）", err, stdout.String())
	}
	if !payload.Interrupted || payload.Scanned != 5 || payload.Failed != 1 {
		t.Fatalf("JSON 统计=%+v want interrupted=true scanned=5 failed=1", payload)
	}
	// stdout 只有一条文档：截掉第一条 JSON 之后不能再有非空内容。
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	var first map[string]any
	if err := dec.Decode(&first); err != nil {
		t.Fatalf("decode first doc: %v", err)
	}
	if _, err := dec.Token(); err == nil {
		t.Fatalf("stdout 里有多余内容（脚本会把它当成第二条文档）：%q", stdout.String())
	}
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "ysmcloset backfill-groups: ") {
		t.Fatalf("stderr 应当只有一行错误，实际 %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "{") {
		t.Fatalf("stderr 混进了 JSON（脚本的 2> 抓不到统计）：%q", stderr.String())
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
