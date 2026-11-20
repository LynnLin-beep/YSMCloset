package perf_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
	"github.com/ysm-model-manager/ymm/tests/perf"
)

// 本文件是「可重复的性能回归测试」：它不是基准报告，而是把报告里的结论钉成
// 一个能在 CI 里跑的断言。规模由 YMM_PERF_MODELS 控制，默认远小于 50k（CI 要在
// 分钟级完成）；YMM_PERF_FULL=1 时用设计稿 §10 的 50,000 规模做真正的验收。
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

// ---- 数据集规模与检索延迟（需要 MariaDB）--------------------------------

// testDSN 建一个独立基准库并返回 (dsn, meta)。
//
// 库名带 pid，避免与本机并行的 ymm-bench 用同一库互相踩。
func testDSN(t *testing.T, ctx context.Context, models int) (string, *mariadb.DB, *perf.Meta) {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("YMM_DB_DSN"))
	admin := strings.TrimSpace(os.Getenv("YMM_DB_ADMIN_DSN"))
	if base == "" || admin == "" {
		t.Fatalf("需要 MariaDB：先 `scripts/mariadb.sh start && scripts/mariadb.sh initdb`，" +
			"再 `. scripts/ci-local-mariadb.sh`（设置 YMM_DB_DSN / YMM_DB_ADMIN_DSN）")
	}
	name := fmt.Sprintf("ymm_bench_test_%d", os.Getpid())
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

	// 单写入者：并发写会在 sources 的间隙锁上互相死锁（见 docs/compat/perf-baseline.md §8），
	// 而每个模型都要递增 settings.catalog_epoch，多写入者本来也在这行上串行。
	// WithRevisions 与基准报告保持一致：让 LEFT JOIN model_revisions 真的被测试到。
	cfg := perf.Config{Models: models, Seed: 42, Workers: 1, ChunkSize: 100, WithRevisions: true}
	meta, err := perf.Generate(ctx, db, dsn, cfg, nil)
	if err != nil {
		t.Fatalf("生成数据集: %v", err)
	}
	return dsn, db, meta
}

// TestSearchLatencyBudget 是设计稿 §10 的可执行版本：同一份数据、同一组用例，
// 断言「预热后 p95 ≤ 300ms」。默认规模小（快），YMM_PERF_FULL=1 时跑 50,000。
func TestSearchLatencyBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	models := 2000
	if os.Getenv("YMM_PERF_FULL") == "1" {
		models = 50000
	} else if v := os.Getenv("YMM_PERF_MODELS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("YMM_PERF_MODELS=%q 不是正整数", v)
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
