package perf_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/tests/perf"
)

// 本文件是「可重复的性能回归测试」：它不是基准报告，而是把报告里的结论钉成
// 一个能在 CI 里跑的断言。规模由 YSMCLOSET_PERF_MODELS 控制，默认远小于 50k（CI 要在
// 分钟级完成）；YSMCLOSET_PERF_FULL=1 时用设计稿 §10 的 50,000 规模做真正的验收。
//
// 与 docs/compat/perf-baseline.md 的关系：报告记录一次给定机器上的实测数字，
// 这里记录「同样的 SQL 形状不应退化成 p95 > 300ms」。两者都跑同一个 perf 包。

// ---- 纯数据形状（不需要数据库）------------------------------------------

func TestDatasetShape(t *testing.T) {
	tags := perf.BuildTags()
	byType := map[domain.TagType]int{}
	for _, tg := range tags {
		byType[tg.Type]++
		if tg.Canonical == "" {
			t.Fatalf("标签 %s 的 canonical 为空", tg.ID)
		}
		if tg.Canonical != strings.ToLower(tg.Canonical) && !hasCJK(tg.Canonical) {
			// 归一必须与 internal/textnorm 一致：ASCII 名字大小写折叠后不应残留大写。
			t.Errorf("标签 %s 的 canonical %q 未归一", tg.ID, tg.Canonical)
		}
	}
	want := map[domain.TagType]int{
		domain.TagAuthor:    perf.AuthorCount,
		domain.TagWork:      perf.WorkCount,
		domain.TagCharacter: perf.CharacterCount,
		domain.TagRating:    perf.RatingCount,
		// 20 个普通自定义标签 + 1 个受限标签（nsfw）。
		domain.TagCustom: perf.CustomCount + 1,
	}
	for typ, n := range want {
		if byType[typ] != n {
			t.Errorf("%s 标签数 = %d, want %d", typ, byType[typ], n)
		}
	}
	// 同类型 canonical 唯一：库里有 UNIQUE(type, canonical)，这里提前保证可复现。
	seen := map[string]bool{}
	for _, tg := range tags {
		key := string(tg.Type) + "|" + tg.Canonical
		if seen[key] {
			t.Errorf("重复标签 %s", key)
		}
		seen[key] = true
	}
}

func TestShapeIsDeterministic(t *testing.T) {
	cfg := perf.Config{Models: 500, Seed: 42}.WithDefaults()
	a := perf.ShapeOf(cfg, 137)
	b := perf.ShapeOf(cfg, 137)
	if a.Name != b.Name || a.UpdatedAt != b.UpdatedAt || a.Rating != b.Rating {
		t.Fatalf("同一 index 两次 ShapeOf 不一致：%+v vs %+v", a, b)
	}
	if !strings.Contains(a.Name, " ") {
		t.Fatalf("模型名 %q 不含空白分词边界", a.Name)
	}
	if !hasCJK(a.Name) {
		t.Fatalf("模型名 %q 不含 CJK，无法触发二元组路径", a.Name)
	}
	// 每个模型至少 5 条标签关联（作者/作品/2 角色/评级）。
	if n := len(a.TagIDs()); n < 5 {
		t.Fatalf("模型 %s 标签关联数 = %d, want >= 5", a.ID, n)
	}
	// updated_at 必须随 index 单调递减（深翻页游标依赖唯一定序）。
	if !perf.ShapeOf(cfg, 10).UpdatedAt.After(perf.ShapeOf(cfg, 11).UpdatedAt) {
		t.Fatal("updated_at 未按 index 递减")
	}
}

func hasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x2E80 {
			return true
		}
	}
	return false
}

// TestGroupAssignmentFollowsIngestRules 钉住「有组库」的生成规则。
//
// 分组不是生成器自己编的：文件名带版本词元，再交给生产的 modelversion.Parse 解析。
// 这条用例断言三件事，任何一条漂了，报告里的「有组库」就不再是那个形状：
//   - 同组成员共享组键与标题（否则每组只有 1 个成员，收敛变成恒等映射）；
//   - 版本号是 1.0/1.1/…（报告里写的就是这个规则）；
//   - version_sort 随版本号严格递增（代表版本 = 最大 sort 的那行）。
func TestGroupAssignmentFollowsIngestRules(t *testing.T) {
	for _, size := range []int{2, 3, 10} {
		cfg := perf.Config{Models: 100, Seed: 42, GroupSize: size}.WithDefaults()
		wantGroups := perf.ExpectedGroupCount(100, size)
		if wantGroups != (100+size-1)/size {
			t.Fatalf("size=%d: ExpectedGroupCount = %d", size, wantGroups)
		}
		for g := 0; g < wantGroups; g++ {
			first, ok := perf.GroupAssignmentOf(cfg, g*size)
			if !ok {
				t.Fatalf("size=%d 组 %d：首个成员未被版本解析器识别", size, g)
			}
			if first.Key == "" || first.Title == "" {
				t.Fatalf("size=%d 组 %d：组键/标题为空（%+v）", size, g, first)
			}
			var prevSort int64 = -1
			for k := 0; k < size; k++ {
				i := g*size + k
				if i >= 100 {
					break
				}
				a, ok := perf.GroupAssignmentOf(cfg, i)
				if !ok {
					t.Fatalf("size=%d 模型 %d：未被版本解析器识别", size, i)
				}
				if a.Key != first.Key || a.Title != first.Title {
					t.Fatalf("size=%d 模型 %d 组键/标题与组首不一致：%+v vs %+v", size, i, a, first)
				}
				wantLabel := fmt.Sprintf("1.%d", k)
				if a.Label != wantLabel {
					t.Fatalf("size=%d 模型 %d 版本号 = %q, want %q", size, i, a.Label, wantLabel)
				}
				if a.Sort <= prevSort {
					t.Fatalf("size=%d 模型 %d version_sort=%d 未严格递增（前一个 %d）",
						size, i, a.Sort, prevSort)
				}
				prevSort = a.Sort
			}
		}
	}

	// 未分组时不应有任何组归属（GroupRelPath 退回旧的 models/<id>.ysm）。
	plain := perf.Config{Models: 10, Seed: 42}.WithDefaults()
	if n := perf.ExpectedGroupCount(plain.Models, plain.GroupSize); n != 0 {
		t.Fatalf("未分组时预期组数 = %d, want 0", n)
	}
	if got := perf.GroupRelPath(plain, 3); got != "models/model-0000003.ysm" {
		t.Fatalf("未分组时的相对路径 = %q（不应带版本后缀）", got)
	}
}

// ---- 数据集规模与检索延迟（需要 MariaDB）--------------------------------

// testDSN 建一个独立基准库并返回 (dsn, meta)。
//
// 库名带 pid，避免与本机并行的 ysmcloset-bench 用同一库互相踩。
func testDSN(t *testing.T, ctx context.Context, models int) (string, *mariadb.DB, *perf.Meta) {
	t.Helper()
	// 单写入者：并发写会在 sources 的间隙锁上互相死锁（见 docs/compat/perf-baseline.md §8），
	// 而每个模型都要递增 settings.catalog_epoch，多写入者本来也在这行上串行。
	// WithRevisions 与基准报告保持一致：让 LEFT JOIN model_revisions 真的被测试到。
	cfg := perf.Config{Models: models, Seed: 42, Workers: 1, ChunkSize: 100, WithRevisions: true}
	return testDSNConfig(t, ctx, "", cfg)
}

// testDSNConfig 用给定 Config 建库灌数据；suffix 用于同一次 go test 里跑多份数据集。
func testDSNConfig(t *testing.T, ctx context.Context, suffix string, cfg perf.Config) (string, *mariadb.DB, *perf.Meta) {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("YSMCLOSET_DB_DSN"))
	admin := strings.TrimSpace(os.Getenv("YSMCLOSET_DB_ADMIN_DSN"))
	if base == "" || admin == "" {
		t.Fatalf("需要 MariaDB：先 `scripts/mariadb.sh start && scripts/mariadb.sh initdb`，" +
			"再 `. scripts/ci-local-mariadb.sh`（设置 YSMCLOSET_DB_DSN / YSMCLOSET_DB_ADMIN_DSN）")
	}
	name := fmt.Sprintf("ysmcloset_bench_test_%d%s", os.Getpid(), suffix)
	dsn, err := perf.Provision(ctx, admin, base, name)
	if err != nil {
		t.Fatalf("建库: %v", err)
	}
	db, err := mariadb.Open(dsn)
	if err != nil {
		t.Fatalf("打开: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		if err := perf.Drop(context.Background(), admin, name); err != nil {
			t.Logf("清理库 %s: %v", name, err)
		}
	})

	meta, err := perf.Generate(ctx, db, dsn, cfg, nil)
	if err != nil {
		t.Fatalf("生成数据集: %v", err)
	}
	return dsn, db, meta
}

// TestSearchLatencyBudget 是设计稿 §10 的可执行版本：同一份数据、同一组用例，
// 断言「预热后 p95 ≤ 300ms」。默认规模小（快），YSMCLOSET_PERF_FULL=1 时跑 50,000。
func TestSearchLatencyBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	models := 2000
	if os.Getenv("YSMCLOSET_PERF_FULL") == "1" {
		models = 50000
	} else if v := os.Getenv("YSMCLOSET_PERF_MODELS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("YSMCLOSET_PERF_MODELS=%q 不是正整数", v)
		}
		models = n
	}

	_, db, meta := testDSN(t, ctx, models)

	// 数据集形状必须与报告里声明的一致，否则「达标」测的是另一份数据。
	if meta.Models != models {
		t.Fatalf("写入模型数 = %d, want %d", meta.Models, models)
	}
	if want := perf.ExpectedModelTags(perf.Config{Models: models, Seed: 42}.WithDefaults()); meta.ModelTags != want {
		t.Fatalf("model_tags = %d, want %d（标签关联规则变化了？）", meta.ModelTags, want)
	}
	if meta.ModelTerms < models*10 {
		t.Fatalf("model_terms = %d，词元表太小，检索路径没有覆盖到", meta.ModelTerms)
	}

	runner := &perf.Runner{DB: db, Meta: meta, Warn: t.Logf}
	if err := runner.Warmup(ctx, 10); err != nil {
		t.Fatalf("预热: %v", err)
	}

	iterations := 20
	started := time.Now()
	summaries := make([]perf.Summary, 0, len(perf.Cases()))
	for _, c := range perf.Cases() {
		s, err := runner.Run(ctx, c, 1, iterations)
		if err != nil {
			t.Fatalf("用例 %s: %v", c.Name, err)
		}
		summaries = append(summaries, s)
		t.Logf("%-18s n=%-3d p50=%7.1fms p95=%7.1fms p99=%7.1fms qps=%6.1f",
			s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.QPS)
	}
	worst, failed := perf.Aggregate(summaries)
	if len(failed) > 0 {
		t.Fatalf("p95 > %.0fms 的用例：%v（最差 %s = %.1fms）",
			perf.TargetP95.Seconds()*1000, failed, worst.Case, worst.P95ms)
	}
	t.Logf("全部用例 p95 ≤ %.0fms；最差 %s = %.1fms；总用时 %.1fs；规模 %d 模型 / %d 关联 / %d 词元",
		perf.TargetP95.Seconds()*1000, worst.Case, worst.P95ms,
		time.Since(started).Seconds(), meta.Models, meta.ModelTags, meta.ModelTerms)
}

// TestVisibilityActuallyFilters 证明基准数据里真的有「对被测主体不可见」的模型。
//
// 没有这条断言，压测可能在全可见集上跑得很漂亮，却从未走过 ACL 过滤分支。
func TestVisibilityActuallyFilters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	_, db, meta := testDSN(t, ctx, 500)

	visible, err := perf.VisibleTotal(ctx, db, meta)
	if err != nil {
		t.Fatalf("统计可见集: %v", err)
	}
	if visible >= meta.Models {
		t.Fatalf("可见模型 %d == 全部 %d：受限标签（%v）没有生效", visible, meta.Models, meta.Restricted)
	}
	if visible < meta.Models*9/10 {
		t.Fatalf("可见模型 %d 过少（全部 %d），隐藏比例与数据集规则不符", visible, meta.Models)
	}
	t.Logf("可见 %d / 全部 %d（受限标签过滤生效）", visible, meta.Models)
}

// TestGenerateGroupedDataset 是「有组库」的可执行规格。
//
// 性能报告里 50k 有组的结论完全依赖这条路径真的写入了组归属：本用例断言库里的
// model_groups 行数、已分组成员数，以及检索侧的收敛倍数（收敛总数 < 逐版本总数）。
// 只信生成器打印的组数是不够的——那只是意图，不是库里的行。
func TestGenerateGroupedDataset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	const (
		models    = 300
		groupSize = 3
	)
	cfg := perf.Config{
		Models: models, Seed: 42, Workers: 1, ChunkSize: 100,
		WithRevisions: true, GroupSize: groupSize,
	}
	_, db, meta := testDSNConfig(t, ctx, "_g3", cfg)

	if want := perf.ExpectedGroupCount(models, groupSize); meta.Groups != want {
		t.Fatalf("model_groups = %d 行, want %d", meta.Groups, want)
	}
	if meta.GroupedModels != models {
		t.Fatalf("已分组模型 = %d, want %d", meta.GroupedModels, models)
	}

	visible, err := perf.VisibleTotalMode(ctx, db, meta, true)
	if err != nil {
		t.Fatalf("统计逐版本可见集: %v", err)
	}
	collapsed, err := perf.VisibleTotalMode(ctx, db, meta, false)
	if err != nil {
		t.Fatalf("统计收敛可见集: %v", err)
	}
	if collapsed >= visible {
		t.Fatalf("收敛总数 %d 不小于逐版本总数 %d：收敛没有生效", collapsed, visible)
	}
	// 收敛后每行代表一整组：可见版本数 / 行数 ≤ groupSize，行数不超过组数。
	// 上界的收紧（每组至少 1 个可见成员）不写成断言：整组都被 ACL 挡掉是合法的，
	// 只是概率极低（3% 的模型隐藏，3 个一组全命中约 2.7e-5）。
	lo, hi := (visible+groupSize-1)/groupSize, meta.Groups
	if collapsed < lo || collapsed > hi {
		t.Fatalf("收敛总数 %d 不在 [%d,%d]（visible=%d, group-size=%d）",
			collapsed, lo, hi, visible, groupSize)
	}
	t.Logf("可见 %d → 收敛 %d（组 %d，每 %d 个一组）", visible, collapsed, meta.Groups, groupSize)
}

// TestRestrictedPctKnob 钉住 gen -restricted-pct 的语义：它控制**带不可读标签的模型比例**，
// 是造"大规模回退集 H"的唯一手段（ADR 0007 的四档数据集就靠它）。
//
// 为什么需要:这个旋钮是性能测量的输入。它一旦静默失效（例如 Shape 里又写回常量 3%），
// 那次测量就会在"以为 H 很大"的前提下得出"H 很大时也不慢"的错误结论——而且没有任何
// 断言会红，因为数据看起来完全正常。
func TestRestrictedPctKnob(t *testing.T) {
	for _, pct := range []int{0, 30} {
		cfg := perf.Config{Models: 5000, Seed: 42, RestrictedPct: pct}
		hidden := 0
		for i := 0; i < cfg.Models; i++ {
			if perf.ShapeOf(cfg, i).Hidden {
				hidden++
			}
		}
		wantPct := pct
		if wantPct == 0 {
			wantPct = perf.DefaultRestrictedPct // 0 ⇒ 历史默认 3%
		}
		// 5,000 个样本上允许 ±40% 的相对偏差（二项分布，3% 档的期望仅 150 个）。
		got := float64(hidden) * 100 / float64(cfg.Models)
		if got < float64(wantPct)*0.6 || got > float64(wantPct)*1.4 {
			t.Fatalf("RestrictedPct=%d ⇒ 实测隐藏比例 %.1f%%（期望 %d%%）", pct, got, wantPct)
		}
	}
	// 同一个模型必须稳定（与写入顺序无关）：这是整个数据集可复现的前提。
	cfg := perf.Config{Models: 100, Seed: 7, RestrictedPct: 30}
	for i := 0; i < cfg.Models; i++ {
		if perf.ShapeOf(cfg, i).Hidden != perf.ShapeOf(cfg, i).Hidden {
			t.Fatalf("ShapeOf(%d) 两次调用不一致", i)
		}
	}
}
