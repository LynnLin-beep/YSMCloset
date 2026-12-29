package main

// migrate-from-sqlite 子命令：把旧 SQLite 库的数据搬到 MariaDB。
//
// 目的：存储后端迁移（docs/adr/0001-storage-mariadb.md）不能要求用户手工导数据。
// 这里只做编排与输出，映射与校验逻辑在 internal/migrate。

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
)

func runMigrateFromSQLite(args []string) error {
	fs := flag.NewFlagSet("migrate-from-sqlite", flag.ExitOnError)
	from := fs.String("from", "", "源 SQLite 数据库文件（必填）")
	dbDSN := fs.String("db-dsn", envOr(envDBDSN, ""), "目标 MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	dryRun := fs.Bool("dry-run", false, "只统计源库行数，不写目标库")
	force := fs.Bool("force", false, "允许写入非空目标库")
	includeSessions := fs.Bool("include-sessions", false, "同时迁移会话（默认不迁移，用户需重新登录）")
	checkpoint := fs.String("checkpoint", "", "进度文件：按表提交并支持中断后续跑（已完成的检查点会被拒绝）")
	since := fs.String("since", "", "只搬运该时间（RFC3339）之后的 audit_events；其他表仍全量")
	allowUnmapped := fs.Bool("allow-unmapped", false,
		"允许源库里有未映射的表/列（默认拒绝：那些数据会被静默丢弃）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" {
		return errors.New("--from 必填（源 SQLite 文件路径）")
	}
	if _, err := os.Stat(*from); err != nil {
		return fmt.Errorf("源库不存在: %w", err)
	}
	dsn := trimSpace(*dbDSN)
	if dsn == "" {
		dsn = trimSpace(os.Getenv(envDBDSN))
	}
	if dsn == "" {
		return fmt.Errorf("需要目标 MariaDB 连接串：--db-dsn 或 %s", envDBDSN)
	}

	started := time.Now()
	report, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath:      *from,
		TargetDSN:       dsn,
		DryRun:          *dryRun,
		Force:           *force,
		IncludeSessions: *includeSessions,
		CheckpointPath:  *checkpoint,
		Since:           *since,
		AllowUnmapped:   *allowUnmapped,
	})
	if err != nil {
		return err
	}

	verb := "已迁移"
	if *dryRun {
		verb = "将迁移"
	}
	fmt.Printf("%s（源 %s）\n", verb, *from)
	for _, t := range report.Tables {
		if *dryRun {
			fmt.Printf("  %-18s 源 %d 行\n", t.Name, t.SourceCount)
		} else {
			fmt.Printf("  %-18s %d 行\n", t.Name, t.Copied)
		}
	}
	if !*dryRun {
		fmt.Printf("  词元索引回填       %d 个模型\n", report.TermsIndexed)
	}
	for _, w := range report.Warnings {
		fmt.Printf("注意：%s\n", w)
	}
	fmt.Printf("耗时 %s\n", time.Since(started).Round(time.Millisecond))
	if *dryRun {
		fmt.Println("（dry-run：未写入目标库）")
	} else {
		fmt.Println("校验通过：逐表计数一致、无外键孤儿、模型词元齐备")
	}
	return nil
}
