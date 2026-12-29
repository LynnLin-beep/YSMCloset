package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

// openTestDB 在临时目录建库，测试结束自动关闭。所有持久层测试都用真实 SQLite 文件，
// 不用内存库：WAL、外键与单写池的行为必须与生产一致。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ysmcloset.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return db
}

func TestOpenAppliesPinnedPragmas(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	for _, tc := range []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"synchronous", "1"}, // NORMAL
		{"foreign_keys", "1"},
		{"busy_timeout", "5000"},
	} {
		var got string
		if err := db.sql.QueryRowContext(ctx, "PRAGMA "+tc.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", tc.pragma, err)
		}
		if got != tc.want {
			t.Errorf("PRAGMA %s = %q, want %q", tc.pragma, got, tc.want)
		}
	}

	// SQLite 单写：连接池必须收缩到 1，读也走同一池，保证代次一致。
	if got := db.sql.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ysmcloset.db")
	ctx := context.Background()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("no embedded migrations")
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	assertAppliedMigrations(t, db, len(migrations))
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db.Close()
	assertAppliedMigrations(t, db, len(migrations))

	// 重复启动不得重复应用：行的 version 集合必须与迁移文件一一对应。
	rows, err := db.sql.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("select versions: %v", err)
	}
	defer rows.Close()
	var got []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	for i, m := range migrations {
		if i >= len(got) || got[i] != m.version {
			t.Fatalf("applied versions = %v, want %v", got, versions(migrations))
		}
	}
}

func TestMigrationVersionsUniqueAndOrdered(t *testing.T) {
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	seen := map[int]bool{}
	for _, m := range migrations {
		if seen[m.version] {
			t.Fatalf("duplicate migration version %d", m.version)
		}
		seen[m.version] = true
		if m.body == "" {
			t.Fatalf("migration %s has empty body", m.name)
		}
	}
}

func assertAppliedMigrations(t *testing.T, db *DB, want int) {
	t.Helper()
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if n != want {
		t.Fatalf("schema_migrations rows = %d, want %d", n, want)
	}
}

func versions(ms []migration) []int {
	out := make([]int, len(ms))
	for i, m := range ms {
		out[i] = m.version
	}
	return out
}
