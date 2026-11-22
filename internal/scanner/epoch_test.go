package scanner

// 本文件钉住「完整对账成功才递增目录代次」（设计稿 §10.4）。
//
// 为什么扫描器要 bump：完整对账会把本轮没见到的来源标成 missing（文件被删/改名），
// 也会把重新出现的来源恢复成 active —— 两者都直接改变「可见集」的形状。若不 bump，
// 旧游标与新加入的分面/计数缓存会继续按上一轮的目录视图回答（键里含 catalogEpoch）。
//
// 为什么只有完整对账才 bump：Complete=false 表示遍历异常（符号链接、大小写冲突、
// 超深、不可读），这一轮**没有**标记任何 missing，来源状态一条未变。周期性对账
// 每几十秒跑一次，若在不完整时也 bump，缓存会被整片打掉（白白回源），而视图并没有变。
//
// 为什么 bump 必须在写事务内：bump 失败必须让整笔回滚，不能留下「来源已标 missing、
// 代次却没变」的窗口 —— 那正是游标看到过期视图的入口。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestReconcileCompleteBumpsCatalogOnce 完整对账成功 → catalogEpoch 恰好 +1。
func TestReconcileCompleteBumpsCatalogOnce(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	if got := store.catalogBumps(); got != 0 {
		t.Fatalf("对账前已经 bump 了 %d 次, want 0", got)
	}
	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !rep.Complete {
		t.Fatalf("Complete = false, diagnostics = %+v", rep.Diagnostics)
	}
	if got := store.catalogBumps(); got != 1 {
		t.Fatalf("完整对账后 catalogEpoch 递增 %d 次, want 1", got)
	}

	// 第二次完整对账再 +1：没有新增/删除来源也会推进 scan_generation 与 updated_at，
	// 规格 §10.4 只要求「完整对账成功后 bump 一次」，不要求先判定是否真的标了 missing
	// （判定要为整根再扫一遍来源表，成本高于收益）。
	if _, err := sc.Reconcile(context.Background(), testRootID, ModeFull); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if got := store.catalogBumps(); got != 2 {
		t.Fatalf("第二次完整对账后 catalogEpoch 递增 %d 次, want 2", got)
	}
}

// TestReconcileIncompleteDoesNotBumpCatalog Complete=false（遍历异常）→ 不 bump。
//
// 用符号链接构造不完整遍历：与 TestReconcileIncompleteDoesNotMarkMissing 同一条
// 注入路径，保证「不标 missing」和「不 bump」是同一条判定，而不是各写一份。
func TestReconcileIncompleteDoesNotBumpCatalog(t *testing.T) {
	root := buildTree(t)
	if err := os.Symlink(filepath.Join(root, "plain", "model.ysm"), filepath.Join(root, "plain", "link.ysm")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rep.Complete {
		t.Fatal("Complete = true despite rejected symlink")
	}
	if store.markMissingCalls() != 0 {
		t.Fatal("MarkMissingNotSeen must not run when the scan is incomplete")
	}
	if got := store.catalogBumps(); got != 0 {
		t.Fatalf("不完整对账 bump 了 %d 次, want 0（视图没有变化，不该打掉缓存）", got)
	}
}

// TestReconcileBumpErrorRollsBack 代次写失败 → 整笔回滚、不报成功。
//
// 若 bump 的错误被吞掉（或 bump 被挪到事务外），这里会看到「来源已登记、代次没变」，
// 游标随即在旧代次上继续可用 —— 正是要防的那个窗口。
func TestReconcileBumpErrorRollsBack(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	store.settings.bumpErr = errors.New("settings row locked")
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err == nil {
		t.Fatal("bump 失败时 Reconcile 必须返回错误")
	}
	if !errors.Is(err, store.settings.bumpErr) {
		t.Fatalf("err = %v, want 原样的 bump 错误", err)
	}
	if rep.Complete {
		t.Fatal("失败批次不得报告 Complete")
	}
	if got := store.relPaths(testRootID); len(got) != 0 {
		t.Fatalf("回滚后不应留下来源记录, got %v", got)
	}
	if got := store.catalogBumps(); got != 0 {
		t.Fatalf("回滚后代次递增次数 = %d, want 0", got)
	}
}
