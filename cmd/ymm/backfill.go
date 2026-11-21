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
	limit := fs.Int("limit", 0, "本次最多处理多少个模型（0 = 不限）")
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
	printBackfillResult(res, *dryRun, *asJSON)
	if err != nil {
		return err
	}
	if res.Failed > 0 {
		// 分组失败不中断回填（派生动作），但整条命令要给出非零退出码，
		// 否则定时脚本会把"部分模型没分组"当成成功。
		return fmt.Errorf("%d 条分组失败，详见 warning 日志", res.Failed)
	}
	return nil
}

// printBackfillResult 输出统计：处理条数 / 变更条数（写入归属、解除归属）/ 耗时。
func printBackfillResult(res ingest.BackfillResult, dryRun, asJSON bool) {
	if asJSON {
		payload := struct {
			DryRun     bool  `json:"dryRun"`
			Scanned    int   `json:"scanned"`
			Assigned   int   `json:"assigned"`
			Detached   int   `json:"detached"`
			Groups     int   `json:"groups"`
			Skipped    int   `json:"skipped"`
			Failed     int   `json:"failed"`
			DurationMS int64 `json:"durationMs"`
		}{
			DryRun: dryRun, Scanned: res.Scanned, Assigned: res.Assigned, Detached: res.Detached,
			Groups: res.Groups, Skipped: res.Skipped, Failed: res.Failed,
			DurationMS: res.Duration.Milliseconds(),
		}
		out, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Println(`{"error":"marshal result"}`)
			return
		}
		fmt.Println(string(out))
		return
	}
	mode := "已写库"
	if dryRun {
		mode = "预演（不写库）"
	}
	fmt.Printf("回填完成｜%s｜处理 %d｜写入归属 %d｜解除归属 %d｜组 %d｜跳过 %d｜失败 %d｜耗时 %s\n",
		mode, res.Scanned, res.Assigned, res.Detached, res.Groups, res.Skipped, res.Failed,
		res.Duration.Round(time.Millisecond))
}
