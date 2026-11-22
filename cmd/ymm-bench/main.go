// Command ymm-bench 是 YMM 的性能基线工具：生成基准数据集、跑负载、采集执行计划。
//
// 用法（所有命令都在仓库根执行，需先 . scripts/env.sh && . scripts/ci-local-mariadb.sh）：
//
//	ymm-bench gen   -db ymm_bench -models 50000          # 生成 50k/250k 数据集（会删库重建）
//	ymm-bench run   -db ymm_bench -concurrency 1 -iterations 100
//	ymm-bench run   -db ymm_bench -concurrency 10 -iterations 500
//	ymm-bench all   -db ymm_bench                        # gen + 预热 + 单并发 + 10 并发
//	ymm-bench explain -db ymm_bench                      # 从 slow_log 取真实 SQL 并 EXPLAIN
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
	"strings"
	"syscall"
	"time"

	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
	"github.com/ysm-model-manager/ymm/tests/perf"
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
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("未知子命令 %q（可用：gen run all explain）", cmd)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ymm-bench: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`ymm-bench — YMM 性能基线

  gen      生成基准数据集（删库重建，经 mariadb.Open + app.Tx 仓储写入）
  run      在已有基准库上跑负载并输出分位延迟
  all      gen + 预热 + 单并发 + 10 并发（一键出报告数字）
  explain  用 MariaDB slow_log 抓真实 SQL 并给出 EXPLAIN

公共参数：
  -dsn       YMM_DB_DSN（默认取环境变量）
  -admin-dsn YMM_DB_ADMIN_DSN（默认取环境变量；gen/all/explain 需要）
  -db        基准库名，必须以 ymm_bench 开头（默认 ymm_bench）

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
		NoAnalyze: !*analyze,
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
	runner := &perf.Runner{DB: db, Meta: meta, Ungrouped: !*grouped, Warn: func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	}}
	fmt.Printf("库=%s 数据集：模型 %d，分组 %d 组/%d 个已分组模型；模式=%s\n",
		o.dbName, meta.Models, meta.Groups, meta.GroupedModels, modeLabel(*grouped))
	if *warmup > 0 {
		fmt.Printf("warmup: %d 轮混合请求（丢弃）\n", *warmup)
		if err := runner.Warmup(ctx, *warmup); err != nil {
			return err
		}
	}
	cases := filterCases(perf.Cases(), *mode)
	summaries := make([]perf.Summary, 0, len(cases))
	started := time.Now()
	for _, c := range cases {
		s, err := runner.Run(ctx, c, *conc, *iterations)
		if err != nil {
			return fmt.Errorf("用例 %s: %w", c.Name, err)
		}
		summaries = append(summaries, s)
		fmt.Fprintf(os.Stderr, "  %-18s n=%-4d p50=%7.1fms p95=%7.1fms p99=%7.1fms qps=%6.1f\n",
			s.Case, s.N, s.P50ms, s.P95ms, s.P99ms, s.QPS)
	}
	worst, failed := perf.Aggregate(summaries)
	fmt.Printf("\n并发=%d 迭代=%d 用时=%.1fs\n", *conc, *iterations, time.Since(started).Seconds())
	printTable(os.Stdout, summaries)
	fmt.Printf("\n最差 p95：%s = %.1f ms（阈值 %.0f ms）\n", worst.Case, worst.P95ms, worst.TargetMS)
	if len(failed) == 0 {
		fmt.Printf("结论：全部用例满足 p95 ≤ %.0f ms\n", perf.TargetP95.Seconds()*1000)
	} else {
		fmt.Printf("结论：不达标，超阈值用例：%s\n", strings.Join(failed, ", "))
	}
	if o.out != "" {
		return writeJSON(o.out, map[string]any{
			"machine":     perf.ProbeMachine(ctx, dsn, o.dataPath),
			"server":      mustSettings(ctx, dsn),
			"dataset":     meta,
			"grouped":     *grouped,
			"mode":        modeLabel(*grouped),
			"db":          o.dbName,
			"concurrency": *conc,
			"iterations":  *iterations,
			"summaries":   summaries,
			"failed":      failed,
		})
	}
	return nil
}

// modeLabel 是报告里用的模式名：默认收敛 vs 逐版本（?grouped=false）。
func modeLabel(grouped bool) string {
	if grouped {
		return "默认（组收敛）"
	}
	return "逐版本（grouped=false）"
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
	fs.StringVar(&o.dsn, "dsn", os.Getenv("YMM_DB_DSN"), "MariaDB DSN（普通用户）")
	fs.StringVar(&o.adminDSN, "admin-dsn", os.Getenv("YMM_DB_ADMIN_DSN"), "MariaDB 管理员 DSN")
	fs.StringVar(&o.dbName, "db", "ymm_bench", "基准库名（必须以 ymm_bench 开头）")
	fs.StringVar(&o.out, "json", "", "把结果写成 JSON（报告证据）")
	fs.StringVar(&o.dataPath, "data-path", ".", "判断磁盘规格用的路径")
	return o
}

func (o *options) validate(needAdmin bool) error {
	if o.dsn == "" {
		return fmt.Errorf("缺少 -dsn / YMM_DB_DSN：先 . scripts/ci-local-mariadb.sh")
	}
	if needAdmin && o.adminDSN == "" {
		return fmt.Errorf("缺少 -admin-dsn / YMM_DB_ADMIN_DSN")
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
