package migration

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// TestCheckpointResumeAfterInterrupt 覆盖"中断后继续"：用上下文取消模拟 Ctrl-C，
// 再用同一检查点续跑，最终数据必须与一次性迁移完全一致。
func TestCheckpointResumeAfterInterrupt(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	cpPath := filepath.Join(t.TempDir(), "migrate.checkpoint.json")

	cfg := migrate.Config{SQLitePath: srcPath, TargetDSN: target, CheckpointPath: cpPath}

	// 后台盯着检查点：提交了 3 张表就取消上下文（相当于运维按了 Ctrl-C）。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if cp, err := migrate.LoadCheckpoint(cpPath); err == nil && cp != nil && len(cp.DoneTables()) >= 3 {
					cancel()
					return
				}
			}
		}
	}()

	if _, err := migrate.Run(ctx, cfg); err == nil {
		t.Fatal("被中断的迁移应返回错误，而不是报告成功")
	}

	cp, err := migrate.LoadCheckpoint(cpPath)
	if err != nil {
		t.Fatalf("读取检查点: %v", err)
	}
	if cp == nil {
		t.Fatal("中断后应留下检查点文件")
	}
	if cp.Completed {
		t.Fatal("中断后的检查点不应标记 completed")
	}
	done := cp.DoneTables()
	if len(done) == 0 {
		t.Fatal("中断后检查点里应至少有一张已提交的表")
	}

	// 续跑：同一检查点、同一源库、同一目标库。
	report, err := migrate.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("用检查点续跑失败: %v", err)
	}
	// 续跑必须真的走"跳过已提交表"的分支，而不是把整库重搬一遍。
	if !hasWarning(report.Warnings, "跳过") {
		t.Fatalf("续跑报告应说明跳过了已提交的表: %v", report.Warnings)
	}

	maria := openMaria(t, target)
	orig := openSQLite(t, srcPath)
	for _, p := range tablePairs {
		if got, want := countQuery(t, maria, "SELECT COUNT(*) FROM "+p.maria),
			countQuery(t, orig, "SELECT COUNT(*) FROM "+p.sqlite); got != want {
			t.Errorf("%s：续跑后 %d 行 vs 源库 %d 行", p.maria, got, want)
		}
	}

	cp2, err := migrate.LoadCheckpoint(cpPath)
	if err != nil {
		t.Fatalf("读取检查点: %v", err)
	}
	if !cp2.Completed {
		t.Fatal("续跑成功后检查点应标记 completed: true")
	}
}

// TestCheckpointCompletedIsRefused 覆盖"已完成检查点重复运行被拒绝"。
func TestCheckpointCompletedIsRefused(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	cpPath := filepath.Join(t.TempDir(), "migrate.checkpoint.json")
	cfg := migrate.Config{SQLitePath: srcPath, TargetDSN: target, CheckpointPath: cpPath}

	if _, err := migrate.Run(context.Background(), cfg); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	_, err := migrate.Run(context.Background(), cfg)
	if err == nil {
		t.Fatal("已完成的检查点应拒绝重复运行")
	}
	// 错误信息要可操作：说明为什么拒绝、怎么办。
	if !strings.Contains(err.Error(), "已完成") || !strings.Contains(err.Error(), "检查点") {
		t.Fatalf("拒绝信息应可操作（提到已完成/检查点）: %v", err)
	}
}

// TestCheckpointWrittenPerTableAndResumableState 确认检查点内容可被运维读懂：
// 每张已提交表都记录行数，且保存是原子替换（不留半写文件）。
func TestCheckpointRecordsCommittedRows(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	cpPath := filepath.Join(t.TempDir(), "migrate.checkpoint.json")
	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target, CheckpointPath: cpPath,
	}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cp, err := migrate.LoadCheckpoint(cpPath)
	if err != nil || cp == nil {
		t.Fatalf("读取检查点: cp=%v err=%v", cp, err)
	}
	if !cp.Completed {
		t.Fatal("检查点应标记 completed")
	}
	// 每张表都要有记录，且行数与目标库一致。
	maria := openMaria(t, target)
	for _, p := range tablePairs {
		prog, ok := cp.Progress(p.maria)
		if !ok {
			t.Errorf("检查点缺少表 %s 的进度", p.maria)
			continue
		}
		if !prog.Done {
			t.Errorf("%s 应标记 done", p.maria)
		}
		if got := countQuery(t, maria, "SELECT COUNT(*) FROM "+p.maria); got != prog.Committed {
			t.Errorf("%s: 检查点记录 %d 行，目标库实际 %d 行", p.maria, prog.Committed, got)
		}
	}
	if cp.Source == "" || cp.Target == "" {
		t.Fatalf("检查点应记录源/目标标识: %+v", cp)
	}
	if strings.Contains(cp.Target, "ysmcloset:ysmcloset@") {
		t.Fatalf("检查点不该把 DSN 口令写进文件: %q", cp.Target)
	}
}
