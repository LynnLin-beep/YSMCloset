package migration

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// TestFreshCheckpointStillRefusesNonEmptyTarget 锁定一条硬性约束：
// 传一个新检查点不能变成"绕过非空目标检查"的后门——只有真正的续跑（从磁盘读回进度）才允许目标非空。
func TestFreshCheckpointStillRefusesNonEmptyTarget(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target,
	}); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	_, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath:     srcPath,
		TargetDSN:      target,
		CheckpointPath: filepath.Join(t.TempDir(), "fresh.checkpoint.json"),
	})
	if err == nil {
		t.Fatal("全新的检查点不能绕过「默认拒绝非空目标」")
	}
	if !strings.Contains(err.Error(), "非空") {
		t.Fatalf("应提示目标库非空（而不是别的失败）: %v", err)
	}
}

// TestForwardToleratesMissingOptionalColumn 覆盖老库缺列：0003 之前没有 roots.trusted。
// 缺列时必须按 fail-closed 的默认值（不可信）迁移，而不是整表跳过或报错。
func TestForwardToleratesMissingOptionalColumn(t *testing.T) {
	srcPath := seedSQLite(t)
	raw, err := sql.Open("sqlite", "file:"+srcPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	if _, err := raw.Exec("ALTER TABLE roots DROP COLUMN trusted"); err != nil {
		_ = raw.Close()
		t.Fatalf("模拟老库（删掉 trusted 列）: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	target := testdb.Create(t)
	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target,
	}); err != nil {
		t.Fatalf("缺可选列的旧库应能迁移: %v", err)
	}
	maria := openMaria(t, target)
	if n := countQuery(t, maria, "SELECT COUNT(*) FROM roots"); n != 1 {
		t.Fatalf("roots=%d，预期 1（缺列不该导致整表跳过）", n)
	}
	// fail-closed：没有 trusted 列的旧库，迁移后必须是"不可信"。
	if n := countQuery(t, maria, "SELECT COUNT(*) FROM roots WHERE trusted = 1"); n != 0 {
		t.Fatalf("缺 trusted 列的旧库迁移后不该有可信根目录，实际 %d 个", n)
	}
}
