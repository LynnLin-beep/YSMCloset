package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"
)

// migrationFS 内嵌 migrations/*.sql。新增迁移只需按 "NNNN_name.sql" 命名放入目录，
// 版本号取自文件名前缀；排序按文件名，重复启动幂等。
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// migration 是一条待应用的迁移。
type migration struct {
	version int
	name    string
	body    string
}

// loadMigrations 按文件名序读取全部内嵌迁移，并校验版本号唯一。
func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("sqlite: read migrations dir: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	out := make([]migration, 0, len(names))
	seen := make(map[int]string, len(names))
	for _, name := range names {
		version, err := parseMigrationVersion(name)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("sqlite: duplicate migration version %d (%s and %s)", version, prev, name)
		}
		seen[version] = name
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("sqlite: read migration %s: %w", name, err)
		}
		out = append(out, migration{version: version, name: name, body: string(body)})
	}
	return out, nil
}

// parseMigrationVersion 从 "0001_init.sql" 取出 1。
func parseMigrationVersion(name string) (int, error) {
	base := strings.TrimSuffix(name, ".sql")
	prefix, _, ok := strings.Cut(base, "_")
	if !ok {
		prefix = base
	}
	v, err := strconv.Atoi(prefix)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("sqlite: migration %q must start with a positive version number", name)
	}
	return v, nil
}

// applyMigrations 依次应用未记录的迁移；每条迁移与其版本记录在同一事务内提交。
func applyMigrations(ctx context.Context, pool *sql.DB, now time.Time) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	applied, err := appliedVersions(ctx, pool)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := applyMigration(ctx, pool, m, now); err != nil {
			return err
		}
	}
	return nil
}

// appliedVersions 返回已应用的迁移版本集合。
// schema_migrations 由 0001 自己创建，因此首次运行前表还不存在。
func appliedVersions(ctx context.Context, pool *sql.DB) (map[int]bool, error) {
	ok, err := tableExists(ctx, pool, "schema_migrations")
	if err != nil {
		return nil, err
	}
	out := map[int]bool{}
	if !ok {
		return out, nil
	}
	rows, err := pool.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: read schema_migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("sqlite: scan schema_migrations: %w", err)
		}
		out[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate schema_migrations: %w", err)
	}
	return out, nil
}

// tableExists 报告给定表是否已存在。
func tableExists(ctx context.Context, pool *sql.DB, name string) (bool, error) {
	var n int
	err := pool.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("sqlite: probe table %s: %w", name, err)
	}
	return n > 0, nil
}

// applyMigration 在一个事务里执行迁移正文并记录版本。
func applyMigration(ctx context.Context, pool *sql.DB, m migration, now time.Time) error {
	sqlTx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin migration %s: %w", m.name, err)
	}
	if _, err := sqlTx.ExecContext(ctx, m.body); err != nil {
		_ = sqlTx.Rollback()
		return fmt.Errorf("sqlite: apply migration %s: %w", m.name, err)
	}
	if _, err := sqlTx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.version, micro(now)); err != nil {
		_ = sqlTx.Rollback()
		return fmt.Errorf("sqlite: record migration %s: %w", m.name, err)
	}
	if err := sqlTx.Commit(); err != nil {
		_ = sqlTx.Rollback()
		return fmt.Errorf("sqlite: commit migration %s: %w", m.name, err)
	}
	return nil
}
