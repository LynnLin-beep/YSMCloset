// Command ysmcloset-bench 是 YSMCloset 的性能基线工具：生成基准数据集、跑负载、采集执行计划。
// Command ysmcloset-bench 是 YSMCloset 的性能基线工具：生成基准数据集、跑负载、采集执行计划。
//
// 用法（所有命令都在仓库根执行，需先 . scripts/env.sh && . scripts/ci-local-mariadb.sh）：
//
//	ysmcloset-bench gen   -db ysmcloset_bench -models 50000          # 生成 50k/250k 数据集（会删库重建）
//	ysmcloset-bench run   -db ysmcloset_bench -concurrency 1 -iterations 100
//	ysmcloset-bench run   -db ysmcloset_bench -concurrency 10 -iterations 500
//	ysmcloset-bench all   -db ysmcloset_bench                        # gen + 预热 + 单并发 + 10 并发
//	ysmcloset-bench explain -db ysmcloset_bench                      # 从 slow_log 取真实 SQL 并 EXPLAIN
//
// 一键复现：scripts/perf-baseline.sh。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"database/sql"

	_ "github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
	"github.com/LynnLin-beep/YSMCloset/tests/perf"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "gen":
		err = runGen(ctx, args)
	case "run":
		err = runMeasure(ctx, args)
	case "all":
		err = runAll(ctx, args)
	case "explain":
		err = runExplain(ctx, args)
	case "keysweep":
		err = runKeySweep(ctx, args)
	case "snapbytes":
		err = runSnapBytes(ctx, args)
	case "cachewatch":
		err = runCacheWatch(ctx, args)
	case "sql":
		err = runSQL(ctx, args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("未知子命令 %q（可用：gen run all explain）", cmd)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ysmcloset-bench: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`ysmcloset-bench — YSMCloset 性能基线

  gen      生成基准数据集（删库重建，经 mariadb.Open + app.Tx 仓储写入）
  run      在已有基准库上跑负载并输出分位延迟
  all      gen + 预热 + 单并发 + 10 并发（一键出报告数字）
  explain  用 MariaDB slow_log 抓真实 SQL 并给出 EXPLAIN
  cachewatch 验证「代次失效」：命中后改标签，再请求必须 miss 且数字更新
  sql      在基准库上跑一条只读 SQL 并给出耗时/扫描行数（量"另一种写法"的成本）

公共参数：
  -dsn       YSMCLOSET_DB_DSN（默认取环境变量）
  -admin-dsn YSMCLOSET_DB_ADMIN_DSN（默认取环境变量；gen/all/explain 需要）
  -db        基准库名，必须以 ysmcloset_bench 开头（默认 ysmcloset_bench）

gen 额外参数：
  -models 50000 -seed 42 -chunk 200 -workers 4 -revisions=true -root /library
  -group-size 0   每 N 个模型一组（经生产路径写 model_groups + models.group_id/
                  version_label/version_sort）；0 = 不分组（历史行为）
  -analyze=true  生成后 ANALYZE TABLE 刷新优化器统计（关掉只用于复现统计缺失）

run 额外参数：
  -concurrency 1 -iterations 100 -warmup 50 -json out.json -case 正则
  -grouped=true   false = 逐版本（等价于 HTTP 的 ?grouped=false，不做组收敛）
`)
}

// ---- gen ------------------------------------------------------------------

func runGen(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("gen", flag.ExitOnError)
	o := commonFlags(fs)
	models := fs.Int("models", 50000, "模型数")
	seed := fs.Int64("seed", 42, "数据种子（固定则数据可复现）")
	chunk := fs.Int("chunk", 200, "每事务写入的模型数")
	workers := fs.Int("workers", 4, "并行写入事务数")
	revisions := fs.Bool("revisions", true, "为每个模型建已发布 revision")
	root := fs.String("root", "/library", "roots.path")
	groupSize := fs.Int("group-size", 0, "每 N 个模型一组（0 = 不分组）")
	restrictedPct := fs.Int("restricted-pct", 0, "带受限标签（被测主体不可见）的模型百分比；0 = 默认 3。\n"+
		"调大它用来造出大规模回退集 H（组头快路径的悬崖，见 docs/adr/0007）")
	analyze := fs.Bool("analyze", true, "生成后 ANALYZE TABLE 刷新优化器统计")
	fs.Parse(args)

	db, dsn, err := openProvisioned(ctx, o, true)
	if err != nil {
		return err
	}
	defer db.Close()

	cfg := perf.Config{
		Models: *models, Seed: *seed, ChunkSize: *chunk, Workers: *workers,
		RootPath: *root, WithRevisions: *revisions, GroupSize: *groupSize,
		RestrictedPct: *restrictedPct,
		NoAnalyze:     !*analyze,
	}
	meta, err := perf.Generate(ctx, db, dsn, cfg, os.Stdout)
	if err != nil {
		return err
	}
	printMeta(os.Stdout, meta)
	if o.out != "" {
		return writeJSON(o.out, map[string]any{"machine": perf.ProbeMachine(ctx, dsn, o.dataPath), "dataset": meta})
	}
	return nil
}

// ---- run ------------------------------------------------------------------

func runMeasure(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	o := commonFlags(fs)
	conc := fs.Int("concurrency", 1, "并发度")
	iterations := fs.Int("iterations", 100, "每个用例的样本数")
	warmup := fs.Int("warmup", 50, "预热轮数（丢弃）")
	mode := fs.String("only", "", "只跑名字匹配的用例（逗号分隔子串）")
	grouped := fs.Bool("grouped", true, "true = 默认组收敛；false = 逐版本（?grouped=false）")
	viaApp := fs.Bool("via-app", false, "经 app.App.Search/Suggest 执行（会经过检索缓存；默认走仓储，不含缓存）")
	dumpSamples := fs.Bool("dump-samples", false, "在 -json 里附每个样本的延迟（毫秒），用于看首次未命中与跨 TTL 尖峰")
	interval := fs.Duration("interval", 0, "样本间隔（只对并发 1 有意义；TTL/SWR 实验用来跨过到期点）")
	cpuProfile := fs.String("cpuprofile", "", "把这段时间的 CPU profile 写到该文件（go tool pprof 读）")
	memProfile := fs.String("memprofile", "", "结束时把堆 profile 写到该文件")
	fs.Parse(args)

	// profile 必须在**测量之前**开始：晚启动会漏掉第一轮的真实成本
	// （首次未命中正是最值得看的那一轮）。
	stopProfile, err := startProfiles(*cpuProfile, *memProfile)
	if err != nil {
		return err
	}
	defer stopProfile()

	db, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer db.Close()

	meta, err := loadMeta(ctx, dsn, o.dbName)
	if err != nil {
		return err
	}
	warn := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	runner := &perf.Runner{DB: db, Meta: meta, Ungrouped: !*grouped, Warn: warn}
	var appRunner *perf.AppRunner
	if *viaApp {
		appRunner, err = openAppRunner(dsn, meta, !*grouped, *interval, warn)
		if err != nil {
			return err
		}
	}
	fmt.Printf("库=%s 数据集：模型 %d，分组 %d 组/%d 个已分组模型；模式=%s；路径=%s\n",
		o.dbName, meta.Models, meta.Groups, meta.GroupedModels, modeLabel(*grouped), perfPathLabel(*viaApp))
	if *viaApp {
		sh, sm, se, sb := appRunner.SnapshotStats()
		fmt.Printf("快照缓存（app 层，代表 id）：起始 hits=%d misses=%d evictions=%d bytes=%d\n", sh, sm, se, sb)
		st, rb, re := appRunner.SWRStats()
		fmt.Printf("SWR（§12）：起始 staleServed=%d backgroundRefreshes=%d backgroundErrors=%d\n", st, rb, re)
	}
	if *viaApp {
		hits, misses, evictions, bytes := appRunner.CacheStats()
		fmt.Printf("缓存（app 层）：TTL=%s 生效；起始 hits=%d misses=%d evictions=%d bytes=%d\n",
			envCacheTTL(), hits, misses, evictions, bytes)
	}
	if *warmup > 0 {
		fmt.Printf("warmup: %d 轮混合请求（丢弃）\n", *warmup)
		if appRunner != nil {
			if err := appRunner.Warmup(ctx, *warmup); err != nil {
				return err
			}
		} else if err := runner.Warmup(ctx, *warmup); err != nil {
			return err
		}
	}
	cases := filterCases(perf.Cases(), *mode)
	summaries := make([]perf.Summary, 0, len(cases))
	samples := map[string][]float64{}
	cacheDeltas := map[string]map[string]int64{}
	fallbacks := map[string]int64{}
	snapDeltas := map[string]map[string]int64{}
	started := time.Now()
	for _, c := range cases {
		if appRunner != nil && c.Kind == perf.KindResolveOnly {
			continue // app 层没有「只做可见性解析」的入口，跳过（不参与判定）
		}
		var (
			s                  perf.Summary
			per                []float64
			h0, m0, e0, b0     int64
			sh0, sm0, se0, sb0 int64
		)
		if appRunner != nil {
			h0, m0, e0, b0 = appRunner.CacheStats()
			sh0, sm0, se0, sb0 = appRunner.SnapshotStats()
		}
		// 回退计数：物化组头路径"静默退回现算"是 ADR 0008 的悬崖，
		// 每个用例都要能看到它，否则"快路径没生效"会被读成"这条 SQL 就这么慢"。
		f0 := runner.HeadFallbackCount()
		if appRunner != nil {
			f0 = appRunner.HeadFallbackCount()
		}
		if appRunner != nil {
			s, per, err = appRunner.Run(ctx, c, *conc, *iterations)
		} else {
			s, err = runner.Run(ctx, c, *conc, *iterations)
		}
		f1 := runner.HeadFallbackCount()
		if appRunner != nil {
			f1 = appRunner.HeadFallbackCount()
		}
		fallbacks[c.Name] = f1 - f0
		if err != nil {
			return fmt.Errorf("用例 %s: %w", c.Name, err)
		}
		summaries = append(summaries, s)
		if *dumpSamples && per != nil {
			samples[c.Name] = per
		}
		if appRunner != nil {
			h1, m1, e1, b1 := appRunner.CacheStats()
			sh1, sm1, se1, sb1 := appRunner.SnapshotStats()
			cacheDeltas[c.Name] = map[string]int64{
				"hits": h1 - h0, "misses": m1 - m0, "evictions": e1 - e0, "bytes": b1 - b0,
			}
			snapDeltas[c.Name] = map[string]int64{
				"hits": sh1 - sh0, "misses": sm1 - sm0, "evictions": se1 - se0, "bytes": sb1 - sb0,
			}
			fmt.Fprintf(os.Stderr, "  %-18s n=%-4d p50=%7.1fms p95=%7.1fms p99=%7.1fms qps=%6.1f  facet(hits=%d misses=%d) snap(hits=%d misses=%d) 退现算=%d\n",
				s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.QPS, h1-h0, m1-m0, sh1-sh0, sm1-sm0, fallbacks[c.Name])
		} else {
			fmt.Fprintf(os.Stderr, "  %-18s n=%-4d p50=%7.1fms p95=%7.1fms p99=%7.1fms qps=%6.1f  退现算=%d\n",
				s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.QPS, fallbacks[c.Name])
		}
	}
	worst, failed := perf.Aggregate(summaries)
	fmt.Printf("\n并发=%d 迭代=%d 用时=%.1fs\n", *conc, *iterations, time.Since(started).Seconds())
	printTable(os.Stdout, summaries)
	if appRunner != nil {
		printCacheTable(os.Stdout, "分面/总数缓存（§10）", cases, cacheDeltas)
		printCacheTable(os.Stdout, "代表 id 快照缓存（§11）", cases, snapDeltas)
	}
	fmt.Printf("\n最差 p95：%s = %.1f ms（阈值 %.0f ms）\n", worst.Case, worst.P95ms, worst.TargetMS)
	if len(failed) == 0 {
		fmt.Printf("结论：全部用例满足 p95 ≤ %.0f ms\n", perf.TargetP95.Seconds()*1000)
	} else {
		fmt.Printf("结论：不达标，超阈值用例：%s\n", strings.Join(failed, ", "))
	}
	if o.out != "" {
		report := map[string]any{
			"machine":     perf.ProbeMachine(ctx, dsn, o.dataPath),
			"server":      mustSettings(ctx, dsn),
			"dataset":     meta,
			"grouped":     *grouped,
			"mode":        modeLabel(*grouped),
			"viaApp":      *viaApp,
			"cacheTTL":    envCacheTTL(),
			"db":          o.dbName,
			"concurrency": *conc,
			"iterations":  *iterations,
			"summaries":   summaries,
			"failed":      failed,
		}
		if appRunner != nil {
			hits, misses, evictions, bytes := appRunner.CacheStats()
			report["cache"] = map[string]int64{"hits": hits, "misses": misses, "evictions": evictions, "bytes": bytes}
			report["cachePerCase"] = cacheDeltas
			sh, sm, se, sb := appRunner.SnapshotStats()
			report["snapshot"] = map[string]int64{"hits": sh, "misses": sm, "evictions": se, "bytes": sb}
			report["snapshotPerCase"] = snapDeltas
			st, rb, re := appRunner.SWRStats()
			report["swr"] = map[string]int64{"staleServed": st, "backgroundRefreshes": rb, "backgroundErrors": re}
		}
		if *dumpSamples {
			report["samples"] = samples
		}
		return writeJSON(o.out, report)
	}
	return nil
}

// openAppRunner 组装真实应用层（wire.Build），用于测量分面/总数缓存。
//
// 为什么走 wire 而不是手搭 Deps：块 3 的被测对象就是"部署时的那条装配"——
// 缓存的配置（YSMCLOSET_CACHE_* 环境变量）、authorizer、planner 都来自同一处；
// 手搭一份会让"测的缓存"与"线上缓存"可能是两套参数。
func openAppRunner(dsn string, meta *perf.Meta, ungrouped bool, interval time.Duration, warn func(string, ...any)) (*perf.AppRunner, error) {
	dataDir := filepath.Join(os.Getenv("YSMCLOSET_TMP"), "bench-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, DataDir: dataDir})
	if err != nil {
		return nil, fmt.Errorf("组装 app（wire）: %w", err)
	}
	return &perf.AppRunner{
		App:       rt.App,
		Store:     rt.DB,
		Meta:      meta,
		Principal: perf.AppPrincipal(meta),
		Interval:  interval,
		Ungrouped: ungrouped,
		Warn:      warn,
	}, nil
}

// perfPathLabel 说明这次测量走的是哪条路径（报告里的数字必须能自证）。
func perfPathLabel(viaApp bool) string {
	if viaApp {
		return "app.Search（含分面/总数缓存）"
	}
	return "仓库直连（无缓存，块 1/2 口径）"
}

// envCacheTTL 打印生效的缓存 TTL（来自 YSMCLOSET_CACHE_TTL，默认 30s），让产物自证。
func envCacheTTL() string {
	if v := strings.TrimSpace(os.Getenv("YSMCLOSET_CACHE_TTL")); v != "" {
		return v + "（YSMCLOSET_CACHE_TTL）"
	}
	return "30s（默认）"
}

// printCacheTable 打印每个用例的缓存命中/未命中（块 3 的命中率证据）。
func printCacheTable(w *os.File, title string, cases []perf.Case, deltas map[string]map[string]int64) {
	fmt.Fprintf(w, "\n%s\n\n| 用例 | hits | misses | 命中率 |\n|---|---:|---:|---:|\n", title)
	for _, c := range cases {
		d, ok := deltas[c.Name]
		if !ok {
			continue
		}
		total := d["hits"] + d["misses"]
		rate := "—"
		if total > 0 {
			rate = fmt.Sprintf("%.0f%%", 100*float64(d["hits"])/float64(total))
		}
		fmt.Fprintf(w, "| %s | %d | %d | %s |\n", c.Name, d["hits"], d["misses"], rate)
	}
}
func modeLabel(grouped bool) string {
	if grouped {
		return "默认（组收敛）"
	}

	return "逐版本（grouped=false）"
}

// ---- cachewatch -----------------------------------------------------------
//
// 验证「代次失效」：缓存命中后改一次标签（走生产写路径 PatchMetadata，它会递增
// catalog_epoch），再请求同一条查询，必须变成 miss 且数字更新。
//
// 为什么一次进程内做完：缓存是**进程内内存**，换进程就等于换缓存，跨进程无法观察命中/失效。
// 为什么用 PatchMetadata 而不是 UPDATE：它是生产里唯一的普通标签写入路径，
// 手工 SQL 改 model_tags 不会 bump 代次，测出来的会是"缓存不失效"的假象。

func runCacheWatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cachewatch", flag.ExitOnError)
	o := commonFlags(fs)
	grouped := fs.Bool("grouped", true, "true = 默认组收敛；false = 逐版本")
	hideHead := fs.Bool("hide-head", false, "改标签时同时给该头挂上只允许另一组读的受限标签（制造 H 非空）")
	fs.Parse(args)

	db, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer db.Close()
	meta, err := loadMeta(ctx, dsn, o.dbName)
	if err != nil {
		return err
	}
	if len(meta.Authors) == 0 {
		return fmt.Errorf("基准库没有 author 标签")
	}
	warn := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	runner, err := openAppRunner(dsn, meta, !*grouped, 0, warn)
	if err != nil {
		return err
	}
	c := caseByName("facet_only")
	if c.Name == "" {
		return fmt.Errorf("找不到 facet_only 用例")
	}

	probe := func(label string) (perf.ProbeResult, error) {
		h0, m0, _, _ := runner.CacheStats()
		f0 := runner.HeadFallbackCount()
		t0 := time.Now()
		res, err := runner.Probe(ctx, c)
		d := time.Since(t0)
		h1, m1, _, _ := runner.CacheStats()
		if err != nil {
			return res, err
		}
		// groupHeadFallback：+1 表示这次重建退回了现算（物化组头没生效，ADR 0008）。
		fmt.Printf("%-10s total=%-6d facetSum=%-8d items=%-3d 耗时=%7.1fms cache(hits+%d misses+%d) groupHeadFallback+%d\n",
			label, res.Total, res.FacetSum, res.Items, float64(d.Microseconds())/1000.0,
			h1-h0, m1-m0, runner.HeadFallbackCount()-f0)
		return res, nil
	}

	before, err := probe("miss(1st)")
	if err != nil {
		return err
	}
	hit, err := probe("hit(2nd)")
	if err != nil {
		return err
	}
	if before.Total != hit.Total || before.FacetSum != hit.FacetSum {
		return fmt.Errorf("命中与未命中的数字不一致：%+v vs %+v", before, hit)
	}
	if hit.FirstID == "" {
		return fmt.Errorf("首页为空，无法挑一个可见模型改标签")
	}

	// 改标签：给首页第一条模型加一个它还没有的 author 标签（走 PatchMetadata）。
	var added domain.TagID
	err = runner.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		tags, err := tx.Models().TagsForModel(ctx, hit.FirstID)
		if err != nil {
			return err
		}
		have := map[domain.TagID]bool{}
		for _, t := range tags {
			have[t.ID] = true
		}
		for _, cand := range meta.Authors {
			if !have[cand] {
				added = cand
				break
			}
		}
		if added == "" {
			return fmt.Errorf("模型 %s 已持有全部 author 标签", hit.FirstID)
		}
		m, err := tx.Models().Get(ctx, hit.FirstID)
		if err != nil {
			return err
		}
		_, err = tx.Models().PatchMetadata(ctx, hit.FirstID, m.RowVersion,
			domain.MetadataPatch{AddTags: patchTags(added, *hideHead)}, time.Now())
		return err
	})
	if err != nil {
		return fmt.Errorf("改标签: %w", err)
	}
	fmt.Printf("改标签：模型 %s += %s（PatchMetadata，已 bump catalog_epoch）\n", hit.FirstID, added)

	after, err := probe("miss(3rd)")
	if err != nil {
		return err
	}
	if after.FacetSum != hit.FacetSum+1 {
		return fmt.Errorf("改标签后分面指纹应 +1：%d → %d（未更新说明缓存没失效）", hit.FacetSum, after.FacetSum)
	}
	fmt.Printf("结论：改标签后命中失效且数字更新（facetSum %d → %d，+1）\n", hit.FacetSum, after.FacetSum)
	return nil
}

// caseByName 按名字精确取用例（filterCases 是子串匹配，这里要唯一）。
func caseByName(name string) perf.Case {
	for _, c := range perf.Cases() {
		if c.Name == name {
			return c
		}
	}
	return perf.Case{}
}

// ---- all ------------------------------------------------------------------

func runAll(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("all", flag.ExitOnError)
	o := commonFlags(fs)
	models := fs.Int("models", 50000, "模型数")
	seed := fs.Int64("seed", 42, "数据种子")
	chunk := fs.Int("chunk", 200, "每事务写入的模型数")
	workers := fs.Int("workers", 4, "并行写入事务数")
	revisions := fs.Bool("revisions", true, "为每个模型建已发布 revision")
	groupSize := fs.Int("group-size", 0, "每 N 个模型一组（0 = 不分组）")
	grouped := fs.Bool("grouped", true, "true = 默认组收敛；false = 逐版本")
	iterations := fs.Int("iterations", 100, "单并发每用例样本数")
	concIterations := fs.Int("concat-iterations", 500, "10 并发每用例样本数")
	warmup := fs.Int("warmup", 50, "预热轮数")
	conc := fs.Int("concurrency", 10, "并发档位")
	fs.Parse(args)

	db, dsn, err := openProvisioned(ctx, o, true)
	if err != nil {
		return err
	}
	defer db.Close()

	cfg := perf.Config{
		Models: *models, Seed: *seed, ChunkSize: *chunk, Workers: *workers,
		WithRevisions: *revisions, GroupSize: *groupSize,
	}
	meta, err := perf.Generate(ctx, db, dsn, cfg, os.Stdout)
	if err != nil {
		return err
	}
	printMeta(os.Stdout, meta)

	runner := &perf.Runner{DB: db, Meta: meta, Ungrouped: !*grouped}
	fmt.Printf("\nwarmup: %d 轮混合请求（丢弃）\n", *warmup)
	if err := runner.Warmup(ctx, *warmup); err != nil {
		return err
	}

	report := map[string]any{
		"machine": perf.ProbeMachine(ctx, dsn, o.dataPath),
		"server":  mustSettings(ctx, dsn),
		"dataset": meta,
		"grouped": *grouped,
		"mode":    modeLabel(*grouped),
	}
	for _, cfg := range []struct {
		conc, iters int
		label       string
	}{
		{1, *iterations, "serial"},
		{*conc, *concIterations, "concurrent"},
	} {
		fmt.Printf("\n=== 并发=%d 每用例样本=%d ===\n", cfg.conc, cfg.iters)
		summaries := make([]perf.Summary, 0, len(perf.Cases()))
		for _, c := range perf.Cases() {
			s, err := runner.Run(ctx, c, cfg.conc, cfg.iters)
			if err != nil {
				return fmt.Errorf("用例 %s: %w", c.Name, err)
			}
			summaries = append(summaries, s)
			fmt.Fprintf(os.Stderr, "  %-18s n=%-4d p50=%7.1f p95=%7.1f p99=%7.1f qps=%6.1f\n",
				s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.QPS)
		}
		worst, failed := perf.Aggregate(summaries)
		printTable(os.Stdout, summaries)
		fmt.Printf("\n最差 p95：%s = %.1f ms；不达标用例：%v\n", worst.Case, worst.P95ms, failed)
		report["p95_target_ms"] = 300
		report[cfg.label] = summaries
		report[cfg.label+"_failed"] = failed
	}
	if o.out != "" {
		return writeJSON(o.out, report)
	}
	return nil
}

// ---- explain --------------------------------------------------------------

func runExplain(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("explain", flag.ExitOnError)
	o := commonFlags(fs)
	grouped := fs.Bool("grouped", true, "true = 采样收敛模式的语句；false = 逐版本（?grouped=false）")
	fs.Parse(args)

	db, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer db.Close()

	meta, err := loadMeta(ctx, dsn, o.dbName)
	if err != nil {
		return err
	}
	traces, err := perf.ExplainSlowQueries(ctx, o.adminDSN, dsn, db, meta, !*grouped)
	if err != nil {
		return err
	}
	for _, t := range traces {
		fmt.Printf("\n### %s\n\n```sql\n%s\n```\n\n", t.Label, wrapSQL(t.SQL))
		fmt.Printf("耗时 %.1f ms，扫描 %d 行，返回 %d 行\n\n", t.QueryTimeMS, t.RowsExamined, t.RowsSent)
		fmt.Printf("```\n%s\n```\n", t.Explain)
		if t.Analyze != "" {
			fmt.Printf("\nANALYZE：\n```\n%s\n```\n", t.Analyze)
		}
	}
	if o.out != "" {
		return writeJSON(o.out, traces)
	}
	return nil
}

// ---- keysweep -------------------------------------------------------------
//
// 多键淘汰实验（块 8-B）：一次进程内构造 ≥12 个互不相同的缓存键，每个键请求 repeats 次
// （第 1 次 miss → 构建，第 2+ 次 hit），看 LRU 淘汰、快照字节预算与"淘汰后重访仍正确"。
//
// 为什么不用 Cases()：用例集是固定的 16 个名字（同一批 key），而这里要的是"十几个不同
// 关键词/筛选组合"，所以直接走 AppRunner.RawSearch。
func runKeySweep(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("keysweep", flag.ExitOnError)
	o := commonFlags(fs)
	repeats := fs.Int("repeats", 3, "每个键请求次数（第 1 次 miss，其余 hit）")
	passes := fs.Int("passes", 1, "把整份键表走几遍（2 = 第二遍就是 LRU 淘汰后的重访）")
	conc := fs.Int("concurrency", 1, "并发度（1 = 逐键串行；>1 时同键的 repeats 并发发出）")
	grouped := fs.Bool("grouped", true, "true = 默认组收敛；false = 逐版本")
	fs.Parse(args)

	db, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer db.Close()
	meta, err := loadMeta(ctx, dsn, o.dbName)
	if err != nil {
		return err
	}
	runner, err := openAppRunner(dsn, meta, !*grouped, 0, func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	})
	if err != nil {
		return err
	}

	type keySpec struct {
		label   string
		query   string
		filters domain.Filters
	}
	tag := func(list []domain.TagID, i int) domain.TagID {
		if len(list) == 0 {
			return ""
		}
		return list[i%len(list)]
	}
	keys := []keySpec{
		{"kw:sak", "sak", domain.Filters{}},
		{"kw:saku", "saku", domain.Filters{}},
		{"kw:sakur", "sakur", domain.Filters{}},
		{"kw:mik", "mik", domain.Filters{}},
		{"kw:hat", "hat", domain.Filters{}},
		{"kw:yuki", "yuki", domain.Filters{}},
		{"f:author0", "", domain.Filters{Author: []domain.TagID{tag(meta.Authors, 0)}}},
		{"f:author1", "", domain.Filters{Author: []domain.TagID{tag(meta.Authors, 1)}}},
		{"f:rating-adult", "", domain.Filters{Rating: []domain.TagID{tag(meta.Ratings, 4)}}},
		{"f:work3", "", domain.Filters{Work: []domain.TagID{tag(meta.Works, 3)}}},
		{"f:custom0", "", domain.Filters{Custom: []domain.TagID{tag(meta.Customs, 0)}}},
		{"f:author2+rating1", "", domain.Filters{Author: []domain.TagID{tag(meta.Authors, 2)}, Rating: []domain.TagID{tag(meta.Ratings, 1)}}},
		{"f:char4", "", domain.Filters{Character: []domain.TagID{tag(meta.Characters, 4)}}},
		{"f:work5+rating2", "", domain.Filters{Work: []domain.TagID{tag(meta.Works, 5)}, Rating: []domain.TagID{tag(meta.Ratings, 2)}}},
	}

	fmt.Printf("库=%s 键数=%d repeats=%d 并发=%d 模式=%s\n", o.dbName, len(keys), *repeats, *conc, modeLabel(*grouped))
	type row struct {
		label        string
		firstMS      float64
		hitP50MS     float64
		hits, misses int64
		evictions    int64
		total        int
		totalsStr    string
		snapBytes    int64
	}
	rows := make([]row, 0, len(keys))
	var (
		totHits, totMiss, totEvict, totErr int64
	)
	started := time.Now()
	for pass := 1; pass <= *passes; pass++ {
		for _, k := range keys {
			fh0, fm0, fe0, _ := runner.CacheStats()
			sh0, sm0, se0, sb0 := runner.SnapshotStats()
			var (
				mu     sync.Mutex
				lats   []time.Duration
				total  int
				totals map[int]int
				errs   int
				next   atomic.Int64
				wg     sync.WaitGroup
			)
			n := *repeats
			if *conc > 1 {
				n = *repeats
			}
			totals = map[int]int{}
			totals = make(map[int]int, 4)
			for w := 0; w < *conc && w < n; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						if int(next.Add(1)) > n {
							return
						}
						t0 := time.Now()
						tot, err := runner.RawSearch(ctx, k.query, k.filters, perf.PageSize)
						d := time.Since(t0)
						mu.Lock()
						if err != nil {
							errs++
						} else {
							lats = append(lats, d)
							total = tot
							totals[tot]++
						}
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			fh1, fm1, fe1, _ := runner.CacheStats()
			sh1, sm1, se1, sb1 := runner.SnapshotStats()
			s := perf.Summarize(k.label, lats, errs, 0, 0)
			first := 0.0
			if len(lats) > 0 {
				first = float64(lats[0].Microseconds()) / 1000.0
			}
			totalsStr := ""
			for v, c := range totals {
				totalsStr += fmt.Sprintf("%d×%d ", v, c)
			}
			rows = append(rows, row{
				label: fmt.Sprintf("p%d:%s", pass, k.label), firstMS: first, hitP50MS: s.P50ms,
				hits: sh1 - sh0, misses: sm1 - sm0, evictions: (fe1 - fe0) + (se1 - se0),
				total: total, totalsStr: totalsStr, snapBytes: sb1,
			})
			totHits += (fh1 - fh0) + (sh1 - sh0)
			totMiss += (fm1 - fm0) + (sm1 - sm0)
			totEvict += (fe1 - fe0) + (se1 - se0)
			totErr += int64(errs)
			_ = sb0
		}
	}
	wall := time.Since(started)
	fmt.Printf("\n| 键 | 首次 miss (ms) | 后续 p50 (ms) | 缓存 hits | 缓存 misses | 淘汰 | total | 不同 total | 快照字节 |\n|---|---:|---:|---:|---:|---:|---:|---|---:|\n")
	for _, r := range rows {
		fmt.Printf("| %s | %.1f | %.1f | %d | %d | %d | %d | %s | %d |\n",
			r.label, r.firstMS, r.hitP50MS, r.hits, r.misses, r.evictions, r.total, r.totalsStr, r.snapBytes)
	}
	sh, sm, se, sb := runner.SnapshotStats()
	st, rb, re := runner.SWRStats()
	fh, fm, fe, fb := runner.CacheStats()
	fmt.Printf("\n合计：用时 %.1fs；缓存 hits=%d misses=%d evictions=%d\n", wall.Seconds(), totHits, totMiss, totEvict)
	fmt.Printf("分面缓存：hits=%d misses=%d evictions=%d bytes=%d\n", fh, fm, fe, fb)
	fmt.Printf("快照缓存：hits=%d misses=%d evictions=%d bytes=%d（上限由 YSMCLOSET_CACHE_* 决定）\n", sh, sm, se, sb)
	fmt.Printf("SWR：staleServed=%d backgroundRefreshes=%d errors=%d；请求错误=%d\n", st, rb, re, totErr)
	if o.out != "" {
		return writeJSON(o.out, map[string]any{
			"db": o.dbName, "repeats": *repeats, "concurrency": *conc,
			"rows": rows, "snapshot": map[string]int64{"hits": sh, "misses": sm, "evictions": se, "bytes": sb},
			"facet":  map[string]int64{"hits": fh, "misses": fm, "evictions": fe, "bytes": fb},
			"swr":    map[string]int64{"staleServed": st, "backgroundRefreshes": rb, "backgroundErrors": re},
			"errors": totErr,
		})
	}
	return nil
}

// ---- snapbytes -------------------------------------------------------------
//
// 审计 `App.SnapshotStats().bytes` 的口径：它到底是"当前存活快照的 sizeOf 之和"
// 还是"最后一份"或"累计"。做法是把 9 个已知规模的键按 LRU 顺序放进去：
//
//  1. 收敛模式无筛选（≈可见集大小，25k 组）
//  2. 逐版本无筛选（≈模型数，50k 行）
//     3-8) 六个小键（关键词/单分面，规模 = 该查询的 TotalEstimate）
//  9. 第 9 个键 → 容量 8 已满，淘汰最旧的那一份
//
// 每一步都把 `SnapshotStats().bytes` 与**按源码公式**算出的期望值比对：
// internal/app/searchcache.go 的 `idSnapshot.sizeOf()` =
// 96 + 28*len(ids) + Σlen(id)，本数据集 id 形如 `model-0000001`（13 字符）。
// 这不是第二份真相：公式只用来审计计数器，断言点仍是"实测 vs 期望差 ≤5%"。
func runSnapBytes(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapbytes", flag.ExitOnError)
	o := commonFlags(fs)
	fs.Parse(args)

	db, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	defer db.Close()
	meta, err := loadMeta(ctx, dsn, o.dbName)
	if err != nil {
		return err
	}
	warn := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }
	grouped, err := openAppRunner(dsn, meta, false, 0, warn)
	if err != nil {
		return err
	}
	// 逐版本臂复用**同一个 App**（缓存挂在 App 上），只把 Ungrouped 置真：
	// 这样两份快照进同一份 LRU，容量与字节计数才是同一套。
	perVersion := *grouped
	perVersion.Ungrouped = true

	// sizeOf 是 internal/app/searchcache.go 的估算公式（审计用，不改生产代码）。
	sizeOf := func(n int, idLen int) int64 {
		return 96 + int64(n)*28 + int64(n*idLen)
	}
	const idLen = len("model-0000001")

	type step struct {
		label string
		total int
		want  int64
		got   int64
		evict int64
	}
	steps := make([]step, 0, 9)
	_, _, _, _ = grouped.SnapshotStats()
	do := func(label string, r *perf.AppRunner, query string, f domain.Filters) error {
		total, err := r.RawSearch(ctx, query, f, perf.PageSize)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		_, _, ev, b := grouped.SnapshotStats()
		steps = append(steps, step{label: label, total: total, want: sizeOf(total, idLen), got: b, evict: ev})
		fmt.Printf("%-18s total=%-6d 期望 sizeOf=%-9d 实测 bytes=%-9d 淘汰累计=%d\n",
			label, total, sizeOf(total, idLen), b, ev)
		return nil
	}

	// 1) 收敛、无筛选（最大的那份）
	if err := do("1:grouped/all", grouped, "", domain.Filters{}); err != nil {
		return err
	}
	// 2) 逐版本、无筛选（更大：一行一个版本）
	if err := do("2:ungrouped/all", &perVersion, "", domain.Filters{}); err != nil {
		return err
	}
	// 3-8) 六个小键
	small := []struct {
		label string
		q     string
		f     domain.Filters
	}{
		{"3:kw:sak", "sak", domain.Filters{}},
		{"4:kw:miku", "miku", domain.Filters{}},
		{"5:f:author0", "", domain.Filters{Author: []domain.TagID{meta.Authors[0]}}},
		{"6:f:work3", "", domain.Filters{Work: []domain.TagID{meta.Works[3]}}},
		{"7:f:custom0", "", domain.Filters{Custom: []domain.TagID{meta.Customs[0]}}},
		{"8:f:char4", "", domain.Filters{Character: []domain.TagID{meta.Characters[4]}}},
	}
	for _, s := range small {
		if err := do(s.label, grouped, s.q, s.f); err != nil {
			return err
		}
	}

	// 断言 1：8 个键放满后，bytes ≈ 8 份 sizeOf 之和（差 ≤5%）
	var sum int64
	for _, s := range steps[:8] {
		sum += s.want
	}
	got8 := steps[7].got
	diff := float64(got8-sum) / float64(sum) * 100
	fmt.Printf("\n[8 键] 期望合计=%d 实测=%d 差=%+.2f%%\n", sum, got8, diff)

	// 9) 第 9 个键：容量 8 已满 → 淘汰最旧那份（第 1 步）
	if err := do("9:kw:yuki", grouped, "yuki", domain.Filters{}); err != nil {
		return err
	}
	got9 := steps[8].got
	evicted := steps[0].want
	drop := float64(got8-got9) / float64(evicted) * 100
	fmt.Printf("[9 键] 淘汰后 bytes=%d（回落 %d，= 被淘汰那份 %d 的 %.1f%%），淘汰计数=%d\n",
		got9, got8-got9, evicted, drop, steps[8].evict-steps[7].evict)

	okBytes := diff > -5 && diff < 5
	okEvict := drop > 95 && drop < 105
	fmt.Printf("\n判定：8 键字节口径 %v（差 %+.2f%%）；第 9 键淘汰回落 %v（%.1f%%）\n",
		okBytes, diff, okEvict, drop)
	if !okBytes || !okEvict {
		return fmt.Errorf("snapbytes: 字节口径与源码公式不一致（8 键差 %+.2f%%，9 键回落 %.1f%%）", diff, drop)
	}
	if o.out != "" {
		return writeJSON(o.out, map[string]any{"steps": steps, "sum8": sum, "got8": got8, "got9": got9, "diffPct": diff, "dropPct": drop})
	}
	return nil
}

// runSQL 在基准库上执行一条只读 SQL，报告耗时、行数与（可选）ANALYZE。
//
// 存在理由：优化 SQL 的唯一诚实做法是**把候选写法量出来**。用应用代码量只能看到
// "整条请求"的总时间，无法分辨"是收敛子查询贵还是分面聚合贵"；而 repo 里没有客户端，
// 这也替代了 mysql CLI（本机的 mariadb 客户端缺 libncurses，跑不起来）。
//
// 安全边界：只允许 SELECT/SHOW/DESCRIBE/EXPLAIN，且库名必须以 ysmcloset_bench 开头
// （ValidateDBName），不会误伤生产库。
func runSQL(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sql", flag.ExitOnError)
	o := commonFlags(fs)
	query := fs.String("q", "", "要执行的只读 SQL（单条，可含换行）")
	repeats := fs.Int("repeats", 3, "重复次数（取中位数；第 1 次可能含缓存预热）")
	analyze := fs.Bool("analyze", false, "再跑一次 ANALYZE FORMAT=JSON 并打印逐表耗时")
	fs.Parse(args)

	if strings.TrimSpace(*query) == "" {
		return fmt.Errorf("缺少 -q：要执行的只读 SQL")
	}
	if err := guardReadOnlySQL(*query); err != nil {
		return err
	}
	_, dsn, err := openExisting(ctx, o)
	if err != nil {
		return err
	}
	// 用裸连接而不是适配器：这里要执行的是"候选查询"，不该被适配器的语句改写影响。
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("打开 %s: %w", o.dbName, err)
	}
	defer db.Close()

	var samples []time.Duration
	var rowsOut int
	var preview []string
	for i := 0; i < maxInt(*repeats, 1); i++ {
		started := time.Now()
		rows, err := db.QueryContext(ctx, *query)
		if err != nil {
			return fmt.Errorf("执行失败: %w", err)
		}
		cols, _ := rows.Columns()
		n := 0
		// 打印前几行的值：只看"返回几行"无法分辨"数对不对"（一次误把 COUNT 写成列
		// 名字都能让形状查询看起来通过）。
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for j := range vals {
				ptrs[j] = &vals[j]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return fmt.Errorf("扫描失败: %w", err)
			}
			if n < 5 {
				parts := make([]string, len(cols))
				for j, v := range vals {
					if b, ok := v.([]byte); ok {
						parts[j] = string(b)
					} else {
						parts[j] = fmt.Sprint(v)
					}
				}
				preview = append(preview, strings.Join(parts, " | "))
			}
			n++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("读取失败: %w", err)
		}
		rows.Close()
		rowsOut = n
		samples = append(samples, time.Since(started))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	fmt.Printf("中位 %7.1fms  最快 %7.1fms  最慢 %7.1fms  返回 %d 行\n",
		float64(samples[len(samples)/2].Microseconds())/1000,
		float64(samples[0].Microseconds())/1000,
		float64(samples[len(samples)-1].Microseconds())/1000, rowsOut)
	for _, line := range preview {
		fmt.Println("  " + line)
	}

	if *analyze {
		var doc string
		if err := db.QueryRowContext(ctx, "ANALYZE FORMAT=JSON "+stripExplainPrefix(*query)).Scan(&doc); err != nil {
			return fmt.Errorf("ANALYZE: %w", err)
		}
		fmt.Println(doc)
	}
	return nil
}

// guardReadOnlySQL 只放行只读语句（防手滑在基准库上写东西）。
func guardReadOnlySQL(query string) error {
	head := strings.ToUpper(strings.TrimSpace(query))
	// SET SESSION 也放行：调优化器开关（join_cache_level 等）是量"另一种计划"的主要手段，
	// 而它只在当前连接上生效，不会改数据。
	for _, prefix := range []string{"SELECT", "WITH", "SHOW", "DESCRIBE", "DESC ", "EXPLAIN", "SET "} {
		if strings.HasPrefix(head, prefix) {
			return nil
		}
	}
	return fmt.Errorf("只允许只读语句（SELECT/WITH/SHOW/DESCRIBE/EXPLAIN）")
}

// stripExplainPrefix 允许用户直接把 "EXPLAIN SELECT ..." 传进来。
func stripExplainPrefix(query string) string {
	trimmed := strings.TrimSpace(query)
	if strings.HasPrefix(strings.ToUpper(trimmed), "EXPLAIN") {
		return strings.TrimSpace(trimmed[len("EXPLAIN"):])
	}
	return trimmed
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// startProfiles 开启可选的 CPU/堆 profile，返回"停止并落盘"的函数。
//
// 为什么放进 CLI 而不是临时改代码：性能结论必须能被别人用同一条命令复现，
// 而且 profile 要覆盖**预热 + 测量**两段（首次未命中的开销全在预热里）。
func startProfiles(cpuPath, memPath string) (func(), error) {
	if cpuPath == "" && memPath == "" {
		return func() {}, nil
	}
	if cpuPath != "" {
		f, err := os.Create(cpuPath)
		if err != nil {
			return nil, fmt.Errorf("创建 CPU profile: %w", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			f.Close()
			return nil, fmt.Errorf("启动 CPU profile: %w", err)
		}
		return func() {
			pprof.StopCPUProfile()
			f.Close()
			if memPath != "" {
				if err := writeHeapProfile(memPath); err != nil {
					fmt.Fprintf(os.Stderr, "ysmcloset-bench: %v\n", err)
				}
			}
		}, nil
	}
	return func() {
		if err := writeHeapProfile(memPath); err != nil {
			fmt.Fprintf(os.Stderr, "ysmcloset-bench: %v\n", err)
		}
	}, nil
}

func writeHeapProfile(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("创建堆 profile: %w", err)
	}
	defer f.Close()
	runtime.GC()
	return pprof.WriteHeapProfile(f)
}

// ---- 辅助 -----------------------------------------------------------------

type options struct {
	dsn      string
	adminDSN string
	dbName   string
	out      string
	dataPath string
}

func commonFlags(fs *flag.FlagSet) *options {
	o := &options{}
	fs.StringVar(&o.dsn, "dsn", os.Getenv("YSMCLOSET_DB_DSN"), "MariaDB DSN（普通用户）")
	fs.StringVar(&o.adminDSN, "admin-dsn", os.Getenv("YSMCLOSET_DB_ADMIN_DSN"), "MariaDB 管理员 DSN")
	fs.StringVar(&o.dbName, "db", "ysmcloset_bench", "基准库名（必须以 ysmcloset_bench 开头）")
	fs.StringVar(&o.out, "json", "", "把结果写成 JSON（报告证据）")
	fs.StringVar(&o.dataPath, "data-path", ".", "判断磁盘规格用的路径")
	return o
}

func (o *options) validate(needAdmin bool) error {
	if o.dsn == "" {
		return fmt.Errorf("缺少 -dsn / YSMCLOSET_DB_DSN：先 . scripts/ci-local-mariadb.sh")
	}
	if needAdmin && o.adminDSN == "" {
		return fmt.Errorf("缺少 -admin-dsn / YSMCLOSET_DB_ADMIN_DSN")
	}
	return perf.ValidateDBName(o.dbName)
}

// openProvisioned 删库重建后打开（gen/all）。
func openProvisioned(ctx context.Context, o *options, needAdmin bool) (*mariadb.DB, string, error) {
	if err := o.validate(needAdmin); err != nil {
		return nil, "", err
	}
	dsn, err := perf.Provision(ctx, o.adminDSN, o.dsn, o.dbName)
	if err != nil {
		return nil, "", err
	}
	db, err := mariadb.Open(dsn)
	if err != nil {
		return nil, "", err
	}
	return db, dsn, nil
}

// openExisting 直接打开已有基准库（run/explain）。
func openExisting(ctx context.Context, o *options) (*mariadb.DB, string, error) {
	if err := o.validate(false); err != nil {
		return nil, "", err
	}
	dsn := perf.ReplaceDatabase(o.dsn, o.dbName)
	db, err := mariadb.Open(dsn)
	if err != nil {
		return nil, "", fmt.Errorf("打开基准库 %s（先跑 gen）: %w", o.dbName, err)
	}
	return db, dsn, nil
}

// loadMeta 从库里的实际数据重建 Meta（run/explain 不该依赖上一次 gen 的内存状态）。
func loadMeta(ctx context.Context, dsn, dbName string) (*perf.Meta, error) {
	meta, err := perf.LoadMeta(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("读取基准库元数据（先跑 gen）: %w", err)
	}
	return meta, nil
}

func filterCases(cases []perf.Case, only string) []perf.Case {
	if only == "" {
		return cases
	}
	needles := strings.Split(only, ",")
	out := make([]perf.Case, 0, len(cases))
	for _, c := range cases {
		for _, n := range needles {
			n = strings.TrimSpace(n)
			if n != "" && strings.Contains(c.Name, n) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func printTable(w *os.File, summaries []perf.Summary) {
	fmt.Fprintf(w, "\n| 用例 | N | p50 (ms) | p95 (ms) | p99 (ms) | max (ms) | QPS | ≤300ms |\n")
	fmt.Fprintf(w, "|---|---:|---:|---:|---:|---:|---:|:--:|\n")
	for _, s := range summaries {
		verdict := "—"
		if s.Eligible {
			if s.Pass {
				verdict = "✅"
			} else {
				verdict = "❌"
			}
		}
		fmt.Fprintf(w, "| %s | %d | %.1f | %.1f | %.1f | %.1f | %.1f | %s |\n",
			s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.MaxMS, s.QPS, verdict)
	}
}

func printMeta(w *os.File, m *perf.Meta) {
	fmt.Fprintf(w, "\n数据集：模型 %d，model_tags %d，model_terms %d，revision %d，生成耗时 %.1fs\n",
		m.Models, m.ModelTags, m.ModelTerms, m.Revisions, float64(m.GenerationMS)/1000)
	fmt.Fprintf(w, "分组：model_groups %d 行，已分组模型 %d（%s）\n",
		m.Groups, m.GroupedModels, m.Config.GroupRule())
}

func mustSettings(ctx context.Context, dsn string) map[string]string {
	s, err := perf.ServerSettings(ctx, dsn)
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	return s
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("\n已写出 %s\n", path)
	return nil
}

// wrapSQL 给长 SQL 每 100 字符折行，避免报告里的代码块横向滚动。
func wrapSQL(sql string) string {
	const width = 100
	fields := strings.Fields(sql)
	var b strings.Builder
	line := 0
	for _, f := range fields {
		if line+len(f)+1 > width && line > 0 {
			b.WriteString("\n")
			line = 0
		}
		if line > 0 {
			b.WriteString(" ")
			line++
		}
		b.WriteString(f)
		line += len(f)
	}
	return b.String()
}

// patchTags 组装本次"改标签"的标签列表：普通 author 标签，可再加上只允许另一组读的
// 受限标签（`perf.CustomHidden`），用来制造"组头被挡"（回退集 H 非空）的场景。
func patchTags(author domain.TagID, hideHead bool) []domain.TagID {
	out := []domain.TagID{author}
	if hideHead {
		out = append(out, perf.CustomHidden)
	}
	return out
}
