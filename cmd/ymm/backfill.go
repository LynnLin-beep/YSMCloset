package main

// backfill-groups：给引入版本组之前入库的模型补上组归属（ADR 0003 §3、设计稿 §3.3）。
//
// 为什么是显式命令而不是启动时自动跑：`group_id IS NULL AND group_locked = 0` 对
// **无版本号**的模型永远成立（它们本就不该入组），启动自动回填会每次重扫并重写这批行，
// 永远收敛不了。显式命令把"一次全表重写"变成有意的运维动作，可重复执行（幂等）。
//
// 默认真写库：回填写的是派生数据（group_id/version_label/version_sort），
// 不改用户可见的正文，且 `--dry-run` 随时可以预演；反过来"默认预演"会让
// "跑过了但没生效"成为常见事故。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ysm-model-manager/ymm/internal/ingest"
	"github.com/ysm-model-manager/ymm/internal/wire"
)

func runBackfillGroups(args []string) error {
	fs := flag.NewFlagSet("backfill-groups", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YMM_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YMM_DATA_DIR", ".data"), "数据目录（预览缓存）")
	batch := fs.Int("batch", 500, "每批处理的来源数（一批一个事务）")
	limit := fs.Int("limit", 0, "本次最多处理多少个模型（0 = 不限；每次运行都从最小来源 ID 重新开始，不会续跑到表尾）")
	dryRun := fs.Bool("dry-run", false, "只统计不写库")
	asJSON := fs.Bool("json", false, "以 JSON 输出统计结果")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *batch <= 0 {
		return errors.New("--batch 必须为正数")
	}
	if *limit < 0 {
		return errors.New("--limit 不能为负数（0 表示不限）")
	}

	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	res, err := rt.Handler().BackfillGroups(context.Background(), ingest.BackfillOptions{
		Batch:  *batch,
		Limit:  *limit,
		DryRun: *dryRun,
	})
	if err != nil {
		// 中途出错（数据库/事务失败）：未提交的那一批已回滚，统计是**部分**结果。
		// 路由本身是契约：中断只能打 stderr（stdout 保持"只有成功才有统计"的口径，
		// 免得脚本把半截输出当成完成），见 reportBackfill。
		reportBackfill(os.Stdout, os.Stderr, res, *dryRun, *asJSON, err)
		return err
	}
	reportBackfill(os.Stdout, os.Stderr, res, *dryRun, *asJSON, nil)
	if res.Failed > 0 {
		// 分组失败不中断回填（派生动作），但整条命令要给出非零退出码，
		// 否则定时脚本会把"部分模型没分组"当成成功。
		return fmt.Errorf("%d 条分组失败，详见 warning 日志", res.Failed)
	}
	return nil
}

// reportBackfill 按成败把统计分派到两个流。
//
// 为什么单独成函数：中断路径的**路由**本身就是对外契约——stdout 只允许出现"成功"的
// 统计，中断只能落 stderr，否则脚本会把半截结果当完成。把两个流作为参数注入，这条
// 规则才能被测试直接钉住，而不是靠调用点"看起来写对了"。
func reportBackfill(stdout, stderr io.Writer, res ingest.BackfillResult, dryRun, asJSON bool, runErr error) {
	if runErr != nil {
		printBackfillResult(stderr, res, dryRun, asJSON, true)
		return
	}
	printBackfillResult(stdout, res, dryRun, asJSON, false)
}

// printBackfillResult 输出统计：处理条数 / 变更条数（写入归属、解除归属）/ 耗时。
//
// interrupted 为 true 时：非 --json 先打一行中断说明（失败批次已回滚），统计标题改成
// 「回填统计（部分）」；--json 则只在 JSON 里带 "interrupted": true，**不**输出前缀行——
// --json 的契约是"一条 JSON 落在同一个流上"，混进一行中文会让脚本解析失败。
func printBackfillResult(out io.Writer, res ingest.BackfillResult, dryRun, asJSON, interrupted bool) {
	if asJSON {
		payload := struct {
			DryRun      bool  `json:"dryRun"`
			Scanned     int   `json:"scanned"`
			Assigned    int   `json:"assigned"`
			Detached    int   `json:"detached"`
			Groups      int   `json:"groups"`
			Skipped     int   `json:"skipped"`
			Failed      int   `json:"failed"`
			DurationMS  int64 `json:"durationMs"`
			Interrupted bool  `json:"interrupted"`
		}{
			DryRun: dryRun, Scanned: res.Scanned, Assigned: res.Assigned, Detached: res.Detached,
			Groups: res.Groups, Skipped: res.Skipped, Failed: res.Failed,
			DurationMS: res.Duration.Milliseconds(), Interrupted: interrupted,
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintln(out, `{"error":"marshal result"}`)
			return
		}
		fmt.Fprintln(out, string(raw))
		return
	}
	mode := "已写库"
	if dryRun {
		mode = "预演（不写库）"
	}
	title := "回填完成"
	if interrupted {
		title = "回填统计（部分）"
		fmt.Fprintln(out, "回填中断（失败批次已回滚，统计为部分结果）")
	}
	fmt.Fprintf(out, "%s｜%s｜处理 %d｜写入归属 %d｜解除归属 %d｜组 %d｜跳过 %d｜失败 %d｜耗时 %s\n",
		title, mode, res.Scanned, res.Assigned, res.Detached, res.Groups, res.Skipped, res.Failed,
		res.Duration.Round(time.Millisecond))
}
