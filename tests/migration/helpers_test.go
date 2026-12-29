package migration

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// seedBase 是种子数据里固定使用的时间基准（与 seedSQLite 一致）。
var seedBase = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// migrateForward 造一个"旧 SQLite 库 + 已迁移的 MariaDB"，返回 (源 SQLite 路径, MariaDB DSN)。
func migrateForward(t *testing.T) (string, string) {
	t.Helper()
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath,
		TargetDSN:  target,
	}); err != nil {
		t.Fatalf("forward migrate: %v", err)
	}
	return srcPath, target
}

// openMaria 打开 MariaDB 库（测试用；连接池自动关闭）。
func openMaria(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open mariadb: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping mariadb: %v", err)
	}
	return db
}

// openSQLite 打开 SQLite 文件（可读写，用于统计）。
//
// 不用 mode=ro：WAL 库只读打开需要 -shm 可写，否则可能报 "unable to open database file"。
func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// fileExists 报告路径是否已存在。
func fileExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	return err == nil
}

// countQuery 执行 COUNT 查询；失败即 Fatal（测试里不做容错）。
func countQuery(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

// tablePair 是同一张表在两侧的名字（差异：groups↔user_groups）。
type tablePair struct{ maria, sqlite string }

// tablePairs 是两套 schema 的全部业务表（不含 sessions 与 MariaDB 独有的 model_terms）。
var tablePairs = []tablePair{
	{"settings", "settings"},
	{"user_groups", "groups"},
	{"users", "users"},
	{"memberships", "memberships"},
	{"tags", "tags"},
	{"tag_aliases", "tag_aliases"},
	{"roots", "roots"},
	{"sources", "sources"},
	{"models", "models"},
	{"model_revisions", "model_revisions"},
	{"model_tags", "model_tags"},
	{"tag_policies", "tag_policies"},
	{"tag_policy_groups", "tag_policy_groups"},
	{"jobs", "jobs"},
	{"preview_artifacts", "preview_artifacts"},
	{"audit_events", "audit_events"},
	{"preview_bindings", "preview_bindings"},
}

// assertSameCounts 逐表比对 MariaDB 与 SQLite 的行数。
func assertSameCounts(t *testing.T, maria, back *sql.DB) {
	t.Helper()
	for _, p := range tablePairs {
		gotSQLite := countQuery(t, back, "SELECT COUNT(*) FROM "+p.sqlite)
		gotMaria := countQuery(t, maria, "SELECT COUNT(*) FROM "+p.maria)
		if gotSQLite != gotMaria {
			t.Errorf("%s→%s 行数不一致：sqlite=%d mariadb=%d", p.maria, p.sqlite, gotSQLite, gotMaria)
		}
	}
}

// appendAuditEvent 往已存在的 SQLite 库里追加一条审计事件（模拟"旧库上线后又产生新事件"）。
func appendAuditEvent(t *testing.T, path, id, action string, at time.Time) {
	t.Helper()
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		return tx.Audit().Append(ctx, domain.AuditEvent{
			ID: domain.AuditEventID(id), Action: action,
			ObjectType: "model", ObjectID: "mdl_1", At: at,
		})
	}); err != nil {
		t.Fatalf("append audit event: %v", err)
	}
}
