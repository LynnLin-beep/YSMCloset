// Package migrate 把旧 SQLite 库的数据搬到 MariaDB。
//
// 背景：存储后端从 SQLite 迁到 MariaDB（docs/adr/0001-storage-mariadb.md）。
// 两个 schema 不是逐字相同（`groups`→`user_groups`、`settings.key`→`setting_key`，
// 且 MariaDB 侧多了 `model_terms` 与若干生成列），所以迁移不是"拷文件"而是显式映射。
//
// 设计取舍：
//   - **不迁移会话**（默认）：token 摘要在旧库里对应的是旧实例的登录态，
//     搬过去等于把旧会话继续授权。需要时用 IncludeSessions 显式开启。
//   - **单事务写入**：所有数据在一个 MariaDB 事务里写完；失败整体回滚，
//     不会留下半套数据。表都不大（单实例模型库），这个代价可以接受。
//   - **迁移后重建词元索引**：`model_terms` 是新概念，必须用 ReindexAll 回填。
//   - **迁移后做校验**：逐表计数比对 + 外键孤儿检查 + 词元非空检查，
//     任何一项不符都报错，不静默"成功"。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
)

// Config 是迁移参数。
type Config struct {
	// SQLitePath 是源数据库文件。
	SQLitePath string
	// TargetDSN 是目标 MariaDB 连接串。
	TargetDSN string
	// DryRun 为 true 时只读源库并报告将要写入的行数，不写目标库。
	DryRun bool
	// Force 允许写入非空的目标库（默认拒绝，避免二次迁移把数据搅乱）。
	Force bool
	// IncludeSessions 迁移会话（默认不迁移，登录态需重新建立）。
	IncludeSessions bool
}

// TableReport 是单表迁移结果。
type TableReport struct {
	Name        string
	Copied      int
	SourceCount int
}

// Report 是整体迁移结果。
type Report struct {
	Tables       []TableReport
	TermsIndexed int
	Warnings     []string
	Duration     time.Duration
}

// table 描述一张表的迁移映射（MariaDB 列 ← SQLite 列）。
type table struct {
	name    string
	columns []string // 目标列（也是源列的同名部分）
	// rename 处理列名不一致的情况：target → source。
	rename map[string]string
	// optional：源库可能缺列（老版本 schema），缺失时写 NULL/默认值。
	optional map[string]string
	// upsert：目标表有 schema 默认行（如 settings 的代次初始值），
	// 需要以源库值覆盖而不是撞主键。
	upsert bool
}

// tables 是迁移顺序（外键依赖在前）。
var tables = []table{
	{name: "settings", columns: []string{"setting_key", "value"}, rename: map[string]string{"setting_key": "key"}, upsert: true},
	{name: "user_groups", columns: []string{"id", "name", "created_at"}, rename: map[string]string{"user_groups": "groups"}},
	{name: "users", columns: []string{"id", "username", "password_hash", "role", "active", "row_version", "created_at", "updated_at"}},
	{name: "memberships", columns: []string{"user_id", "group_id"}},
	{name: "sessions", columns: []string{"token_hash", "user_id", "created_at", "expires_at", "last_seen_at"}},
	{name: "tags", columns: []string{"id", "type", "name", "canonical", "created_at"}},
	{name: "tag_aliases", columns: []string{"alias", "type", "tag_id", "canonical"}},
	{name: "roots", columns: []string{"id", "path", "label", "enabled", "created_at"},
		optional: map[string]string{"trusted": "trusted"}},
	{name: "sources", columns: []string{"id", "root_id", "rel_path", "file_kind", "size_bytes", "mtime_ns",
		"content_digest", "generation", "status", "scan_generation", "created_at", "updated_at"}},
	{name: "models", columns: []string{"id", "source_id", "display_name", "search_key", "state",
		"published_revision_id", "candidate_revision_id", "row_version", "created_at", "updated_at"}},
	{name: "model_revisions", columns: []string{"id", "model_id", "generation", "input_digest",
		"format_family", "format_version", "version_bucket", "capabilities", "probe_evidence",
		"diagnostics", "ir_digest", "created_at", "published_at"}},
	{name: "model_tags", columns: []string{"model_id", "tag_id"}},
	{name: "tag_policies", columns: []string{"tag_id", "updated_at"}},
	{name: "tag_policy_groups", columns: []string{"tag_id", "group_id"}},
	{name: "jobs", columns: []string{"id", "kind", "dedupe_key", "state", "attempts", "lease_owner",
		"lease_expires_at", "payload", "last_error", "created_at", "updated_at", "finished_at"}},
	{name: "preview_artifacts", columns: []string{"id", "revision_id", "kind", "media_type",
		"size_bytes", "digest", "rel_path", "created_at"}},
	{name: "audit_events", columns: []string{"id", "actor_user_id", "action", "object_type",
		"object_id", "detail", "at"}},
	{name: "preview_bindings", columns: []string{"id", "package_source_id", "plain_source_id",
		"package_digest", "package_version", "created_by", "created_at", "invalidated_at",
		"invalidated_reason"}},
}

// Run 执行迁移。
func Run(ctx context.Context, cfg Config) (*Report, error) {
	started := time.Now()
	if cfg.SQLitePath == "" || cfg.TargetDSN == "" {
		return nil, fmt.Errorf("migrate: 需要源 SQLite 路径与目标 MariaDB DSN")
	}
	src, err := sql.Open("sqlite", "file:"+cfg.SQLitePath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("migrate: 打开源库: %w", err)
	}
	defer src.Close()
	var probe int
	if err := src.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&probe); err != nil {
		return nil, fmt.Errorf("migrate: 源库不可读（不是 SQLite 文件？）: %w", err)
	}

	// 先用适配器打开一次：它会建立/迁移目标 schema。
	// 没有这一步，后续按表写入会在 "table doesn.t exist" 处失败（空库首次迁移）。
	if boot, err := mariadb.Open(cfg.TargetDSN); err != nil {
		return nil, fmt.Errorf("migrate: 初始化目标库 schema: %w", err)
	} else {
		_ = boot.Close()
	}

	dst, err := sql.Open("mysql", cfg.TargetDSN)
	if err != nil {
		return nil, fmt.Errorf("migrate: 打开目标库: %w", err)
	}
	defer dst.Close()

	report := &Report{}
	if !cfg.Force {
		empty, err := targetEmpty(ctx, dst)
		if err != nil {
			return nil, err
		}
		if !empty {
			return nil, fmt.Errorf("migrate: 目标库非空；确认要覆盖请加 --force（不会删除已有数据，但会冲突失败）")
		}
	}
	if !cfg.IncludeSessions {
		report.Warnings = append(report.Warnings, "未迁移 sessions：用户需重新登录（加 --include-sessions 可迁移）")
	}

	// 只读源库并统计，再决定是否写。
	rowsByTable := map[string][][]any{}
	presentTables := map[string]bool{}
	for _, t := range tables {
		if t.name == "sessions" && !cfg.IncludeSessions {
			continue
		}
		rows, cols, err := readTable(ctx, src, t)
		if err != nil {
			return nil, err
		}
		presentTables[t.name] = true
		rowsByTable[t.name] = rows
		report.Tables = append(report.Tables, TableReport{Name: t.name, SourceCount: len(rows), Copied: 0})
		_ = cols
	}
	if cfg.DryRun {
		report.Duration = time.Since(started)
		return report, nil
	}

	// 单事务写入：失败整体回滚。
	tx, err := dst.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("migrate: 开始事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// models.published_revision_id 与 model_revisions.model_id 是互相引用，
	// 任何单一插入顺序都会撞外键。迁移是一次性作业，关掉本会话的外键检查，
	// 提交后再用孤儿检查（verify）证明完整性，比拆两阶段更新更不容易出错。
	if _, err := tx.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=0"); err != nil {
		return nil, fmt.Errorf("migrate: 关闭外键检查: %w", err)
	}
	for _, t := range tables {
		if t.name == "sessions" && !cfg.IncludeSessions {
			continue
		}
		rows := rowsByTable[t.name]
		if err := insertRows(ctx, tx, t, rows); err != nil {
			return nil, err
		}
		for i := range report.Tables {
			if report.Tables[i].Name == t.name {
				report.Tables[i].Copied = len(rows)
				break
			}
		}
	}
	if _, err := tx.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=1"); err != nil {
		return nil, fmt.Errorf("migrate: 恢复外键检查: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("migrate: 提交: %w", err)
	}

	// 词元索引是新概念，必须回填。
	db, err := mariadb.Open(cfg.TargetDSN)
	if err != nil {
		return nil, fmt.Errorf("migrate: 打开目标库（回填词元）: %w", err)
	}
	defer db.Close()
	n, err := db.ReindexAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("migrate: 回填词元索引: %w", err)
	}
	report.TermsIndexed = n

	if err := verify(ctx, src, dst, cfg, report); err != nil {
		return nil, err
	}
	report.Duration = time.Since(started)
	return report, nil
}

// readTable 读取源表；表不存在时返回空集并记录警告（老库可能没有新表）。
func readTable(ctx context.Context, src *sql.DB, t table) ([][]any, []string, error) {
	srcName := t.name
	if v, ok := t.rename[t.name]; ok {
		srcName = v
	}
	cols := make([]string, 0, len(t.columns))
	for _, c := range t.columns {
		if s, ok := t.rename[c]; ok {
			cols = append(cols, s)
			continue
		}
		cols = append(cols, c)
	}
	query := "SELECT " + strings.Join(cols, ", ") + " FROM " + srcName
	rows, err := src.QueryContext(ctx, query)
	if err != nil {
		if isMissingTable(err) || isMissingColumn(err) {
			// 老库没有这张表/列：跳过（迁移是向前兼容的，不要求源库有全部新表）。
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("migrate: 读取 %s: %w", srcName, err)
	}
	defer rows.Close()

	out := [][]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, fmt.Errorf("migrate: 扫描 %s: %w", srcName, err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("migrate: 遍历 %s: %w", srcName, err)
	}
	return out, cols, nil
}

// insertRows 批量写入目标表（每批 500 行）。
func insertRows(ctx context.Context, tx *sql.Tx, t table, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	const batch = 500
	for start := 0; start < len(rows); start += batch {
		end := start + batch
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		placeholders := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)*len(t.columns))
		for _, row := range chunk {
			ph := make([]string, len(t.columns))
			for i := range t.columns {
				ph[i] = "?"
			}
			placeholders = append(placeholders, "("+strings.Join(ph, ", ")+")")
			args = append(args, row...)
		}
		query := "INSERT INTO " + t.name + " (" + strings.Join(t.columns, ", ") + ") VALUES " +
			strings.Join(placeholders, ", ")
		if t.upsert {
			// 以源库值为准覆盖：目标表可能有 schema 默认行。
			query += " ON DUPLICATE KEY UPDATE " + t.columns[len(t.columns)-1] + "=VALUES(" + t.columns[len(t.columns)-1] + ")"
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("migrate: 写入 %s（第 %d 行起）: %w", t.name, start+1, err)
		}
	}
	return nil
}

// targetEmpty 判断目标库是否为空（只看我们迁移的业务表）。
func targetEmpty(ctx context.Context, dst *sql.DB) (bool, error) {
	// 只检查业务表：`settings` 由迁移自带默认行（policy_epoch/catalog_epoch），
	// 它永远非空，把它算进来会导致「空库也被判定为非空」。
	business := []string{"models", "users", "roots", "tags", "sources", "jobs", "audit_events"}
	for _, name := range business {
		var n int
		if err := dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+name).Scan(&n); err != nil {
			return false, fmt.Errorf("migrate: 检查目标表 %s: %w", name, err)
		}
		if n > 0 {
			return false, nil
		}
	}
	return true, nil
}

// verify 逐表计数 + 关键完整性检查。
func verify(ctx context.Context, src, dst *sql.DB, cfg Config, report *Report) error {
	problems := []string{}
	for _, t := range tables {
		if t.name == "sessions" && !cfg.IncludeSessions {
			continue
		}
		srcName := t.name
		if v, ok := t.rename[t.name]; ok {
			srcName = v
		}
		var srcCount int
		err := src.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+srcName).Scan(&srcCount)
		if err != nil && (isMissingTable(err) || isMissingColumn(err)) {
			continue // 源库没有这张表
		}
		if err != nil {
			return fmt.Errorf("migrate: 校验源表 %s: %w", srcName, err)
		}
		var dstCount int
		if err := dst.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.name).Scan(&dstCount); err != nil {
			return fmt.Errorf("migrate: 校验目标表 %s: %w", t.name, err)
		}
		if srcCount != dstCount {
			problems = append(problems, fmt.Sprintf("%s: 源 %d vs 目标 %d", t.name, srcCount, dstCount))
		}
	}
	// 外键孤儿
	orphans := map[string]string{
		"model_tags(tag)":   "SELECT COUNT(*) FROM model_tags mt LEFT JOIN tags t ON t.id=mt.tag_id WHERE t.id IS NULL",
		"model_tags(model)": "SELECT COUNT(*) FROM model_tags mt LEFT JOIN models m ON m.id=mt.model_id WHERE m.id IS NULL",
		"memberships(user)": "SELECT COUNT(*) FROM memberships mm LEFT JOIN users u ON u.id=mm.user_id WHERE u.id IS NULL",
		"memberships(grp)":  "SELECT COUNT(*) FROM memberships mm LEFT JOIN user_groups g ON g.id=mm.group_id WHERE g.id IS NULL",
		"models(published)": "SELECT COUNT(*) FROM models m LEFT JOIN model_revisions r ON r.id=m.published_revision_id WHERE m.published_revision_id IS NOT NULL AND r.id IS NULL",
		"revisions(model)":  "SELECT COUNT(*) FROM model_revisions r LEFT JOIN models m ON m.id=r.model_id WHERE m.id IS NULL",
	}
	for name, q := range orphans {
		var n int
		if err := dst.QueryRowContext(ctx, q).Scan(&n); err != nil {
			return fmt.Errorf("migrate: 校验 %s: %w", name, err)
		}
		if n > 0 {
			problems = append(problems, fmt.Sprintf("%s 存在 %d 条孤儿记录", name, n))
		}
	}
	// 词元索引：有名字的模型必须有词元
	var modelsMissingTerms int
	if err := dst.QueryRowContext(ctx, `SELECT COUNT(*) FROM models m
		WHERE m.display_name <> '' AND NOT EXISTS (SELECT 1 FROM model_terms t WHERE t.model_id = m.id)`).
		Scan(&modelsMissingTerms); err != nil {
		return fmt.Errorf("migrate: 校验词元: %w", err)
	}
	if modelsMissingTerms > 0 {
		problems = append(problems, fmt.Sprintf("%d 个模型没有词元索引", modelsMissingTerms))
	}
	if len(problems) > 0 {
		return fmt.Errorf("migrate: 校验失败：\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

func isMissingTable(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist")
}

func isMissingColumn(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "unknown column")
}
