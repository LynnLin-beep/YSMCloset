package mariadb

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
		return nil, fmt.Errorf("mariadb: read migrations dir: %w", err)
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
			return nil, fmt.Errorf("mariadb: duplicate migration version %d (%s and %s)", version, prev, name)
		}
		seen[version] = name
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, fmt.Errorf("mariadb: read migration %s: %w", name, err)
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
		return 0, fmt.Errorf("mariadb: migration %q must start with a positive version number", name)
	}
	return v, nil
}

// applyMigrations 依次应用未记录的迁移。
//
// MariaDB 的 DDL 会隐式提交，因此「迁移正文 + 版本记录」不可能是一个原子事务；
// 正文里的 DDL 一律写成幂等形式（IF NOT EXISTS / DROP ... IF EXISTS），
// 使中途失败后的重跑仍然收敛。
func applyMigrations(ctx context.Context, pool *sql.DB, now time.Time) error {
	if err := ensureMigrationTable(ctx, pool); err != nil {
		return err
	}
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

// ensureMigrationTable 建立版本表。版本表本身不属于任何迁移，避免「首次运行前表不存在」
// 的引导问题（sqlite 版把这一步放在 0001 里，MariaDB 放在代码里更直接）。
func ensureMigrationTable(ctx context.Context, pool *sql.DB) error {
	const ddl = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INT    NOT NULL PRIMARY KEY,
		applied_at BIGINT NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`
	if _, err := pool.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("mariadb: create schema_migrations: %w", err)
	}
	return nil
}

// appliedVersions 返回已应用的迁移版本集合。
func appliedVersions(ctx context.Context, pool *sql.DB) (map[int]bool, error) {
	rows, err := pool.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("mariadb: read schema_migrations: %w", err)
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("mariadb: scan schema_migrations: %w", err)
		}
		out[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate schema_migrations: %w", err)
	}
	return out, nil
}

// applyMigration 逐条执行迁移正文（语句自己切分，不依赖 DSN 的 multiStatements），
// 全部成功后再记录版本。
func applyMigration(ctx context.Context, pool *sql.DB, m migration, now time.Time) error {
	stmts, err := splitStatements(m.body)
	if err != nil {
		return fmt.Errorf("mariadb: parse migration %s: %w", m.name, err)
	}
	for i, stmt := range stmts {
		if _, err := pool.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("mariadb: apply migration %s (statement %d): %w", m.name, i+1, err)
		}
	}
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.version, micro(now)); err != nil {
		return fmt.Errorf("mariadb: record migration %s: %w", m.name, err)
	}
	return nil
}

// splitStatements 把迁移正文切成单条语句。
//
// 只支持本目录里实际用到的语法：单引号字符串、反引号标识符、"--" 行注释。
// 有意不依赖 multiStatements：那会把「一条语句」的边界交给连接参数，写错时更难排查。
func splitStatements(body string) ([]string, error) {
	var (
		out     []string
		cur     strings.Builder
		inQuote byte // 0 / '\'' / '`'
	)
	flush := func() {
		stmt := strings.TrimSpace(cur.String())
		cur.Reset()
		if stmt != "" {
			out = append(out, stmt)
		}
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch {
		case inQuote != 0:
			cur.WriteByte(c)
			if c == '\\' && inQuote == '\'' && i+1 < len(body) {
				// 字符串里的反斜杠转义：把下一个字节一并吃进来，避免误判结束引号。
				i++
				cur.WriteByte(body[i])
				continue
			}
			if c == inQuote {
				if i+1 < len(body) && body[i+1] == inQuote {
					i++
					cur.WriteByte(body[i])
					continue
				}
				inQuote = 0
			}
		case c == '\'' || c == '`':
			inQuote = c
			cur.WriteByte(c)
		case c == '-' && i+1 < len(body) && body[i+1] == '-':
			for i < len(body) && body[i] != '\n' {
				i++
			}
			cur.WriteByte('\n')
		case c == ';':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	if inQuote != 0 {
		return nil, fmt.Errorf("unterminated quoted literal")
	}
	flush()
	return out, nil
}
