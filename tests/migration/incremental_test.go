package migration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// TestSinceCopiesOnlyNewerAuditEvents 覆盖 --since：只有 audit_events 被按 at 过滤，
// 其余表仍然全量（不是 CDC）。
func TestSinceCopiesOnlyNewerAuditEvents(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)

	// 种子库有 2 条审计（base、base+1s）；--since 取 base+1s 时只应搬第 2 条。
	since := seedBase.Add(time.Second).UTC().Format(time.RFC3339)
	report, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath,
		TargetDSN:  target,
		Since:      since,
	})
	if err != nil {
		t.Fatalf("migrate --since: %v", err)
	}

	maria := openMaria(t, target)
	if got := countQuery(t, maria, "SELECT COUNT(*) FROM audit_events"); got != 1 {
		t.Fatalf("audit_events=%d，预期只搬 1 条（at >= %s）", got, since)
	}
	var action string
	if err := maria.QueryRow("SELECT action FROM audit_events").Scan(&action); err != nil {
		t.Fatalf("读审计事件: %v", err)
	}
	if action != "review.approve" {
		t.Fatalf("搬到的是 %q，预期 review.approve（较晚的那条）", action)
	}
	// 其他表仍然全量。
	if got := countQuery(t, maria, "SELECT COUNT(*) FROM models"); got != 1 {
		t.Fatalf("models=%d，预期 1（--since 不应影响非审计表）", got)
	}
	// 报告要明确说清限制，不能让人以为是 CDC。
	if !hasWarning(report.Warnings, "audit_events") || !hasWarning(report.Warnings, "CDC") {
		t.Fatalf("报告应说明 --since 只对 audit_events 生效且不是 CDC: %v", report.Warnings)
	}
}

// TestSinceAppendsToExistingTarget 覆盖真正的增量用法：整库迁完之后，
// 旧库又产生了新审计事件，用 --since 只追加新的那几条。
func TestSinceAppendsToExistingTarget(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)

	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target,
	}); err != nil {
		t.Fatalf("full migrate: %v", err)
	}
	maria := openMaria(t, target)
	before := countQuery(t, maria, "SELECT COUNT(*) FROM audit_events")
	modelsBefore := countQuery(t, maria, "SELECT COUNT(*) FROM models")

	// 旧库重新上线了一会儿：又写了两条审计。
	appendAuditEvent(t, srcPath, "aud_later_1", "model.patch", seedBase.Add(10*time.Second))
	appendAuditEvent(t, srcPath, "aud_later_2", "model.patch", seedBase.Add(11*time.Second))

	since := seedBase.Add(5 * time.Second).UTC().Format(time.RFC3339)
	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target, Force: true, Since: since,
	}); err != nil {
		t.Fatalf("incremental migrate: %v", err)
	}

	if got := countQuery(t, maria, "SELECT COUNT(*) FROM audit_events"); got != before+2 {
		t.Fatalf("audit_events=%d，预期 %d（追加 2 条）", got, before+2)
	}
	// 非审计表是"重放"而不是"翻倍"：--since 模式下插入是幂等的。
	if got := countQuery(t, maria, "SELECT COUNT(*) FROM models"); got != modelsBefore {
		t.Fatalf("models=%d，预期不变（仍为 %d）", got, modelsBefore)
	}
}

// TestSinceRejectsBadTime 覆盖参数校验：--since 不是 RFC3339 时立刻报错。
func TestSinceRejectsBadTime(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	_, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath, TargetDSN: target, Since: "2026-03-04 05:06:07",
	})
	if err == nil {
		t.Fatal("非 RFC3339 的 --since 应被拒绝")
	}
	if !strings.Contains(err.Error(), "RFC3339") {
		t.Fatalf("错误信息应提示 RFC3339 格式: %v", err)
	}
}

// hasWarning 判断报告里是否有包含 sub 的提示。
func hasWarning(warnings []string, sub string) bool {
	for _, w := range warnings {
		if strings.Contains(w, sub) {
			return true
		}
	}
	return false
}
