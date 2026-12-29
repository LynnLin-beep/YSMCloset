package main

// migrate-to-sqlite 子命令：把 MariaDB 的数据搬回 SQLite（回滚路径）。
//
// 为什么需要它：ADR 0001 的补充决定把 SQLite 保留为可配置的备选后端（单文件部署、
// 离线环境、tests/parity 的参照实现）。既然能往前迁，就必须能往回搬，否则
// 「迁移失败」没有可执行的退路。
//
// 这里只做编排与输出；列映射、写入与校验都在 internal/migrate（与正向共用一份映射）。
//
// 与正向的对应关系：`migrate-from-sqlite` ↔ `migrate-to-sqlite`，
// 参数方向相反（`--from` 是 SQLite 文件，`--to` 是 SQLite 文件）。

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
)

func runMigrateToSQLite(args []string) error {
	fs := flag.NewFlagSet("migrate-to-sqlite", flag.ExitOnError)
	to := fs.String("to", "", "目标 SQLite 数据库文件（必填；不存在会被创建）")
	dbDSN := fs.String("db-dsn", envOr(envDBDSN, ""), "源 MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	dryRun := fs.Bool("dry-run", false, "只统计源库行数，不创建也不写目标库")
	force := fs.Bool("force", false, "允许写入非空目标库（同键数据会冲突失败，建议换新路径）")
	includeSessions := fs.Bool("include-sessions", false, "同时迁移会话（默认不迁移，用户需重新登录）")
	since := fs.String("since", "", "只搬运该时间（RFC3339）之后的 audit_events；其他表仍全量")
	allowUnmapped := fs.Bool("allow-unmapped", false,
		"允许源库里有未映射的表/列（默认拒绝：那些数据会被静默丢弃）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *to == "" {
		return errors.New("--to 必填（目标 SQLite 文件路径）")
	}
	dsn := trimSpace(*dbDSN)
	if dsn == "" {
		dsn = trimSpace(os.Getenv(envDBDSN))
	}
	if dsn == "" {
		return fmt.Errorf("需要源 MariaDB 连接串：--db-dsn 或 %s", envDBDSN)
	}

	started := time.Now()
	report, err := migrate.RunToSQLite(context.Background(), migrate.Config{
		AllowUnmapped:   *allowUnmapped,
		FromDSN:         dsn,
		ToSQLitePath:    *to,
		DryRun:          *dryRun,
		Force:           *force,
		IncludeSessions: *includeSessions,
		Since:           *since,
	})
	if err != nil {
		return err
	}

	verb := "已回滚到"
	if *dryRun {
		verb = "将回滚到"
	}
	fmt.Printf("%s %s（源 MariaDB）\n", verb, *to)
	for _, t := range report.Tables {
		if *dryRun {
			fmt.Printf("  %-18s 源 %d 行\n", t.Name, t.SourceCount)
		} else {
			fmt.Printf("  %-18s %d 行\n", t.Name, t.Copied)
		}
	}
	if !*dryRun {
		fmt.Printf("  %-18s %d 行（应等于 models 行数）\n", "FTS 索引", report.FTSRows)
	}
	for _, w := range report.Warnings {
		fmt.Printf("注意：%s\n", w)
	}
	fmt.Printf("耗时 %s\n", time.Since(started).Round(time.Millisecond))
	if *dryRun {
		fmt.Println("（dry-run：未创建/未写入目标 SQLite 库）")
	} else {
		fmt.Println("校验通过：逐表计数一致、无外键孤儿、FTS 索引与 models 行数一致")
	}
	return nil
}
