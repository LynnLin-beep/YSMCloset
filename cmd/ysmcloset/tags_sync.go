package main

// tags-sync：一次性执行「文件名 ↔ 自定义标签」同步（ADR 0002）。
//
// 默认预演（--dry-run 语义）：只打印会发生什么，不动文件。
// 必须显式 --apply 才真正重命名，因为这是对用户文件的破坏性操作。

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
)

func runTagsSync(args []string) error {
	fs := flag.NewFlagSet("tags-sync", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录（预览缓存）")
	rootPath := fs.String("root", "", "要同步的根目录绝对路径（须已在管理器中登记）")
	rootID := fs.String("root-id", "", "或直接给根 ID（与 --root 二选一）")
	apply := fs.Bool("apply", false, "真正修改文件与数据库（默认只预演）")
	asJSON := fs.Bool("json", false, "以 JSON 输出完整报告")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*rootPath == "") == (*rootID == "") {
		return errors.New("--root 与 --root-id 必须给且只给一个")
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

	target := domain.RootID(*rootID)
	if target == "" {
		target, err = findRootByPath(rt.DB, *rootPath)
		if err != nil {
			return err
		}
	}

	report, err := rt.Scanner.SyncFilenames(context.Background(), target, *apply)
	if err != nil {
		return err
	}
	if *asJSON {
		out, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(out))
		return nil
	}

	mode := "预演（不会改文件）"
	if *apply {
		mode = "已应用"
	}
	fmt.Printf("根 %s｜%s｜扫描 %d｜补标签 %d｜改名 %d｜跳过 %d\n",
		target, mode, report.Scanned, report.Tagged, report.Renamed, report.Skipped)
	for _, d := range report.Diagnostics {
		fmt.Printf("注意：%s %s\n", d.Code, d.Message)
	}
	for _, e := range report.Entries {
		if e.Reason == domain.FilenameSyncUnchanged {
			continue
		}
		fmt.Printf("  %-20s %s", e.Reason, e.OldRelPath)
		if e.NewRelPath != "" {
			fmt.Printf(" → %s", e.NewRelPath)
		}
		if len(e.CreatedTags) > 0 {
			fmt.Printf("  新建标签=%v", e.CreatedTags)
		}
		if len(e.AttachedTags) > 0 {
			fmt.Printf("  附加标签=%v", e.AttachedTags)
		}
		if e.Detail != "" {
			fmt.Printf("  （%s）", e.Detail)
		}
		fmt.Println()
	}
	if !*apply {
		fmt.Println("这是预演。确认无误后加 --apply 执行。")
	}
	_ = os.Stdout
	return nil
}
