// Package migrate 在 SQLite 与 MariaDB 之间搬运存量数据。
//
// 背景：存储后端从 SQLite 迁到 MariaDB（docs/adr/0001-storage-mariadb.md）。
// 两个 schema 不是逐字相同（`groups`→`user_groups`、`settings.key`→`setting_key`，
// 且 MariaDB 侧多了 `model_terms` 与若干生成列），所以迁移不是"拷文件"而是显式映射。
// 映射只有一份（下面的 tables），正反两个方向都由它派生，避免两套列名各自漂移。
//
// 两个方向：
//   - Run：SQLite → MariaDB（正向，上线路径）。
//   - RunToSQLite：MariaDB → SQLite（反向，回滚路径）。
//
// 设计取舍：
//   - **不迁移会话**（默认）：token 摘要在旧库里对应的是旧实例的登录态，
//     搬过去等于把旧会话继续授权。需要时用 IncludeSessions 显式开启。
//   - **默认单事务写入**：所有数据在一个 MariaDB 事务里写完；失败整体回滚，
//     不会留下半套数据。表都不大（单实例模型库），这个代价可以接受。
//   - **可选的可恢复写入**（CheckpointPath）：改成"每张表一个事务 + 提交后立刻落盘
//     检查点"。代价是失去整次迁移的原子性——中断后目标库处于"部分表已提交"的状态，
//     只有配合同一个检查点续跑才能收敛；收益是大库失败不必从头再来。
//   - **可选的增量追加**（Since）：只对 append-only 表 `audit_events` 按 `at` 过滤，
//     其余表仍全量重放。**这不是 CDC**：源库的 UPDATE/DELETE 不会被同步。
//   - **反向不迁 `model_terms`**：SQLite 侧没有这张表，检索索引由 `models` 上的
//     FTS5 触发器自动重建（词元是新后端的实现细节，不是数据）。
//   - **迁移后重建词元索引**：`model_terms` 是新概念，必须用 ReindexAll 回填。
//   - **迁移后做校验**：逐表计数比对 + 外键孤儿检查 + 索引/词元检查，
//     任何一项不符都报错，不静默"成功"。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
)

// auditTable 是唯一支持增量过滤的 append-only 表。
const auditTable = "audit_events"

// Config 是迁移参数（正反两个方向共用）。
type Config struct {
	// ---- 正向：SQLite → MariaDB ----

	// SQLitePath 是源数据库文件。
	SQLitePath string
	// TargetDSN 是目标 MariaDB 连接串。
	TargetDSN string

	// ---- 反向：MariaDB → SQLite ----

	// FromDSN 是反向迁移的源 MariaDB 连接串。
	FromDSN string
	// ToSQLitePath 是反向迁移的目标 SQLite 文件（不存在会被创建）。
	ToSQLitePath string

	// ---- 两个方向共用 ----

	// DryRun 为 true 时只读源库并报告将要写入的行数，不写目标库。
	DryRun bool
	// Force 允许写入非空的目标库（默认拒绝，避免二次迁移把数据搅乱）。
	Force bool
	// IncludeSessions 迁移会话（默认不迁移，登录态需重新建立）。
	IncludeSessions bool
	// CheckpointPath（仅正向）是进度文件路径：设置后按表提交并支持中断续跑。
	CheckpointPath string
	// Since（RFC3339）只把 audit_events 中 at >= Since 的行搬过去；其余表仍全量。
	// 只对 append-only 表有效，不是 CDC。
	Since string
}

// TableReport 是单表迁移结果。
type TableReport struct {
	Name        string
	Copied      int
	SourceCount int
}

// Report 是整体迁移结果。
type Report struct {
	Tables []TableReport
	// TermsIndexed 是回填的词元条数（仅正向）。
	TermsIndexed int
	// FTSRows 是反向迁移后 SQLite 侧 models_fts 的行数（正向恒为 0）。
	FTSRows  int
	Warnings []string
	Duration time.Duration
}

// direction 是搬运方向；同一份表映射按方向交换"源/目标"角色。
type direction int

const (
	// toMariaDB 是正向：SQLite → MariaDB。
	toMariaDB direction = iota
	// toSQLite 是反向：MariaDB → SQLite。
	toSQLite
)

// table 描述一张表的迁移映射（MariaDB 列 ← SQLite 列）。
type table struct {
	name    string
	columns []string // MariaDB 列（也是 SQLite 列的同名部分）
	// rename 处理名字不一致的情况：MariaDB 名 → SQLite 名。
	// 键既可以是表名（`user_groups`→`groups`），也可以是列名（`setting_key`→`key`）。
	rename map[string]string
	// optional：SQLite 侧可能缺列（老版本 schema），缺失时写入这里的默认值。
	optional map[string]any
	// upsert：目标表有 schema 默认行（如 settings 的代次初始值），
	// 需要以源库值覆盖而不是撞主键。
	upsert bool
}

// colPair 是一列在两个方向上的对应关系。
type colPair struct {
	target string // 目标列（INSERT 用）
	source string // 源列（SELECT 用）
	// fallback 是该列在源库缺失时写入的常量（仅 optional 列有）。
	fallback any
	optional bool
}

// tableMap 是一张表在某个方向上的具体映射。
type tableMap struct {
	name   string    // 目标表名
	source string    // 源表名
	cols   []colPair // 目标列 ← 源列（顺序即 INSERT 的列序）
}

// sourceColumns 返回 SELECT 列表；withOptional=false 时跳过可选列（老库没有它们）。
func (m tableMap) sourceColumns(withOptional bool) []string {
	out := make([]string, 0, len(m.cols))
	for _, c := range m.cols {
		if c.optional && !withOptional {
			continue
		}
		out = append(out, c.source)
	}
	return out
}

// targetColumns 返回 INSERT 的列名。
func (m tableMap) targetColumns() []string {
	out := make([]string, len(m.cols))
	for i, c := range m.cols {
		out[i] = c.target
	}
	return out
}

// fallbacks 返回可选列的默认值（顺序与 cols 中的可选列一致）。
func (m tableMap) fallbacks() []any {
	out := make([]any, 0, len(m.cols))
	for _, c := range m.cols {
		if c.optional {
			out = append(out, c.fallback)
		}
	}
	return out
}

// hasOptional 报告是否有可选列（决定缺列时能否降级重读）。
func (m tableMap) hasOptional() bool {
	for _, c := range m.cols {
		if c.optional {
			return true
		}
	}
	return false
}

// mapFor 把"MariaDB 视角"的表定义转成指定方向的映射。
func (t table) mapFor(dir direction) tableMap {
	m := tableMap{name: t.name, source: t.name}
	if v, ok := t.rename[t.name]; ok {
		if dir == toMariaDB {
			m.source = v
		} else {
			m.name = v
		}
	}
	for _, c := range t.columns {
		m.cols = append(m.cols, t.colPair(c, dir))
	}
	// 可选列排在后面：缺列时只需在行尾补默认值。
	keys := make([]string, 0, len(t.optional))
	for k := range t.optional {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, c := range keys {
		m.cols = append(m.cols, t.colPair(c, dir))
	}
	return m
}

// colPair 生成单列映射。
func (t table) colPair(c string, dir direction) colPair {
	p := colPair{target: c, source: c}
	if v, ok := t.rename[c]; ok {
		if dir == toMariaDB {
			p.source = v
		} else {
			p.target = v
		}
	}
	if fb, ok := t.optional[c]; ok {
		p.fallback = fb
		p.optional = true
	}
	return p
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
	// trusted 是 0003 才加的列：老库没有时按不可信（0）处理，保持 fail-closed。
	{name: "roots", columns: []string{"id", "path", "label", "enabled", "created_at"},
		optional: map[string]any{"trusted": int64(0)}},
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
	{name: auditTable, columns: []string{"id", "actor_user_id", "action", "object_type",
		"object_id", "detail", "at"}},
	{name: "preview_bindings", columns: []string{"id", "package_source_id", "plain_source_id",
		"package_digest", "package_version", "created_by", "created_at", "invalidated_at",
		"invalidated_reason"}},
}

// plannedTable 是一张待写的表：映射 + 已读入内存的源行。
type plannedTable struct {
	t    table
	m    tableMap
	rows [][]any
}

// Run 执行正向迁移（SQLite → MariaDB）。
func Run(ctx context.Context, cfg Config) (*Report, error) {
	started := time.Now()
	if cfg.SQLitePath == "" || cfg.TargetDSN == "" {
		return nil, fmt.Errorf("migrate: 需要源 SQLite 路径（--from）与目标 MariaDB DSN（--db-dsn）")
	}
	since, err := parseSince(cfg.Since)
	if err != nil {
		return nil, err
	}
	// 检查点要在动数据之前读：已完成的检查点必须立刻拒绝。
	cp, err := prepareCheckpoint(cfg, since, cfg.DryRun)
	if err != nil {
		return nil, err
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
	// 没有这一步，后续按表写入会在 "table doesn't exist" 处失败（空库首次迁移）。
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
	// 续跑时目标库本来就非空（上次已提交的表还在）：只有全新迁移才要求空库。
	// 判定依据是"检查点是否从磁盘读回来的"，而不是"有没有传 --checkpoint"——
	// 否则传一个新检查点就能绕过"默认拒绝非空目标"。
	if (cp == nil || !cp.resumed) && !cfg.Force {
		empty, err := targetEmpty(ctx, dst)
		if err != nil {
			return nil, err
		}
		if !empty {
			return nil, fmt.Errorf("migrate: 目标库非空；确认要覆盖请加 --force（不会删除已有数据，但会冲突失败）。" +
				"若这是上次中断的库，请带上同一个 --checkpoint 续跑")
		}
	}
	if !cfg.IncludeSessions {
		report.Warnings = append(report.Warnings, "未迁移 sessions：用户需重新登录（加 --include-sessions 可迁移）")
	}
	if since != nil {
		report.Warnings = append(report.Warnings,
			fmt.Sprintf("--since %s 只对 append-only 表 %s 生效（按 at 过滤），其余表仍全量重放；"+
				"这不是 CDC：源库的 UPDATE/DELETE 不会被同步", since.Format(time.RFC3339), auditTable))
	}

	plan, err := readPlan(ctx, src, toMariaDB, cfg.IncludeSessions, since, cp, report)
	if err != nil {
		return nil, err
	}
	if cp != nil {
		if skipped := cp.DoneTables(); len(skipped) > 0 {
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("续跑：跳过检查点里已提交的 %d 张表（%s）", len(skipped), strings.Join(skipped, ", ")))
		}
	}
	if cfg.DryRun {
		report.Duration = time.Since(started)
		return report, nil
	}
	// 先把检查点落盘：即使第一张表就崩了，运维也能看到这次迁移的源/目标与增量条件。
	if cp != nil {
		if err := cp.save(); err != nil {
			return nil, err
		}
	}

	// 增量/续跑必须幂等：同一行可能已经写过一次（中断重放，或 --since 追加时的边界行）。
	idempotent := cp != nil || since != nil
	if err := writePlanMariaDB(ctx, dst, plan, idempotent, cp); err != nil {
		return nil, err
	}
	// 报告实际写入行数。
	reportWriteCounts(report, plan)

	// 词元索引是新概念，必须回填；重复回填是幂等的。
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

	if err := verifyMariaDB(ctx, src, dst, cfg.IncludeSessions, since); err != nil {
		return nil, err
	}
	// 校验通过才算完成；只在这里写 completed: true。
	if cp != nil {
		cp.Completed = true
		if err := cp.save(); err != nil {
			return nil, err
		}
	}
	report.Duration = time.Since(started)
	return report, nil
}

// parseSince 解析增量条件（空串表示全量）。
func parseSince(raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("migrate: --since 需要 RFC3339 时间（例如 2026-03-04T05:06:07Z）：%q: %w", raw, err)
	}
	t = t.UTC()
	return &t, nil
}

// readPlan 按迁移顺序读取待写表。
//
// 检查点里已完成的表直接跳过（不读源库、不重写），report 里用已提交行数占位。
func readPlan(ctx context.Context, src *sql.DB, dir direction, includeSessions bool,
	since *time.Time, cp *Checkpoint, report *Report) ([]plannedTable, error) {
	var plan []plannedTable
	for _, t := range tables {
		if t.name == "sessions" && !includeSessions {
			continue
		}
		m := t.mapFor(dir)
		if cp != nil {
			if p, ok := cp.Progress(t.name); ok && p.Done {
				report.Tables = append(report.Tables, TableReport{Name: m.name, Copied: p.Committed})
				continue
			}
		}
		rows, err := readSource(ctx, src, m, since)
		if err != nil {
			return nil, err
		}
		plan = append(plan, plannedTable{t: t, m: m, rows: rows})
		report.Tables = append(report.Tables, TableReport{Name: m.name, SourceCount: len(rows)})
	}
	return plan, nil
}

// reportWriteCounts 把实际写入行数填进报告。
func reportWriteCounts(report *Report, plan []plannedTable) {
	for _, p := range plan {
		for i := range report.Tables {
			if report.Tables[i].Name == p.m.name {
				report.Tables[i].Copied = len(p.rows)
				break
			}
		}
	}
}

// readSource 读取源表；返回 nil 表示源库没有这张表（老库/新库都可能缺表）。
func readSource(ctx context.Context, db *sql.DB, m tableMap, since *time.Time) ([][]any, error) {
	rows, err := readSourceRows(ctx, db, m, true, since)
	switch {
	case err == nil:
		return rows, nil
	case isMissingTable(err):
		return nil, nil
	case isMissingColumn(err) && m.hasOptional():
		// 老库缺可选列（如 0003 之前的 roots.trusted）：按必需列重读，缺的列补默认值。
		req, retryErr := readSourceRows(ctx, db, m, false, since)
		if retryErr != nil {
			if isMissingTable(retryErr) {
				return nil, nil
			}
			return nil, fmt.Errorf("migrate: 读取 %s: %w", m.source, retryErr)
		}
		fb := m.fallbacks()
		for i := range req {
			req[i] = append(req[i], fb...)
		}
		return req, nil
	default:
		return nil, fmt.Errorf("migrate: 读取 %s: %w", m.source, err)
	}
}

// readSourceRows 执行一次 SELECT；withOptional 控制是否包含可选列。
func readSourceRows(ctx context.Context, db *sql.DB, m tableMap, withOptional bool,
	since *time.Time) ([][]any, error) {
	cols := m.sourceColumns(withOptional)
	query := "SELECT " + strings.Join(cols, ", ") + " FROM " + m.source
	var args []any
	// 增量只对 append-only 表按 at 过滤；其余表没有可靠的时间轴，不该假装支持。
	if since != nil && m.source == auditTable {
		query += " WHERE at >= ?"
		args = append(args, since.UnixMicro())
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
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
			return nil, fmt.Errorf("migrate: 扫描 %s: %w", m.source, err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("migrate: 遍历 %s: %w", m.source, err)
	}
	return out, nil
}

// upsertClause 生成"全列覆盖"的 upsert 子句；方言差异只在这一处。
type upsertClause func(columns []string) string

// mariaDBUpsert 是 MySQL/MariaDB 的 ON DUPLICATE KEY UPDATE 全列覆盖。
func mariaDBUpsert(columns []string) string {
	parts := make([]string, len(columns))
	for i, c := range columns {
		parts[i] = c + "=VALUES(" + c + ")"
	}
	return " ON DUPLICATE KEY UPDATE " + strings.Join(parts, ", ")
}

// sqliteUpsert 是 SQLite 的 ON CONFLICT DO UPDATE 全列覆盖。
//
// 不用 INSERT OR REPLACE：那是"先删后插"，会触发 ON DELETE CASCADE
// 把 models 的子表（revisions/tags/词元）一起删掉。
func sqliteUpsert(columns []string) string {
	parts := make([]string, len(columns))
	for i, c := range columns {
		parts[i] = c + "=excluded." + c
	}
	return " ON CONFLICT DO UPDATE SET " + strings.Join(parts, ", ")
}

// execer 是 *sql.Tx / *sql.Conn 的公共子集。
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

const (
	// insertBatchRows 是单条 INSERT 的批大小。
	insertBatchRows = 500
	// maxInsertParams 防止超出驱动的占位符上限（超过就缩批）。
	maxInsertParams = 30000
)

// writeTable 分批写入一张表；upsert 非 nil 时按主键/唯一键幂等覆盖。
func writeTable(ctx context.Context, ex execer, m tableMap, rows [][]any, upsert upsertClause) error {
	if len(rows) == 0 {
		return nil
	}
	targets := m.targetColumns()
	batch := insertBatchRows
	if n := len(targets) * batch; n > maxInsertParams {
		batch = maxInsertParams / len(targets)
		if batch < 1 {
			batch = 1
		}
	}
	head := "INSERT INTO " + m.name + " (" + strings.Join(targets, ", ") + ") VALUES "
	tail := ""
	if upsert != nil {
		tail = upsert(targets)
	}
	for start := 0; start < len(rows); start += batch {
		end := start + batch
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		placeholders := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)*len(targets))
		rowPh := "(" + strings.TrimSuffix(strings.Repeat("?,", len(targets)), ",") + ")"
		for _, row := range chunk {
			placeholders = append(placeholders, rowPh)
			args = append(args, row...)
		}
		if _, err := ex.ExecContext(ctx, head+strings.Join(placeholders, ", ")+tail, args...); err != nil {
			hint := ""
			if isDuplicateKey(err) {
				hint = "；目标库已有同键数据：推荐换一个新的目标路径（--force 不会清空已有数据）"
			}
			return fmt.Errorf("migrate: 写入 %s（第 %d 行起）: %w%s", m.name, start+1, err, hint)
		}
	}
	return nil
}

// writePlanMariaDB 按表写入 MariaDB。
//
// 两条路径：
//   - cp == nil：所有表共用一个事务（默认，失败整体回滚）。
//   - cp != nil：每张表一个事务，提交后立刻写检查点（中断可续跑）。
func writePlanMariaDB(ctx context.Context, dst *sql.DB, plan []plannedTable, idempotent bool, cp *Checkpoint) error {
	// 外键检查是会话变量：跨事务必须固定在同一条连接上。
	conn, err := dst.Conn(ctx)
	if err != nil {
		return fmt.Errorf("migrate: 获取目标连接: %w", err)
	}
	defer conn.Close()
	// models.published_revision_id 与 model_revisions.model_id 是互相引用，
	// 任何单一插入顺序都会撞外键。迁移是一次性作业，关掉本会话的外键检查，
	// 提交后再用孤儿检查（verify）证明完整性，比拆两阶段更新更不容易出错。
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=0"); err != nil {
		return fmt.Errorf("migrate: 关闭外键检查: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "SET FOREIGN_KEY_CHECKS=1") }()

	upsertFor := func(t table) upsertClause {
		if idempotent || t.upsert {
			return mariaDBUpsert
		}
		return nil
	}

	if cp == nil {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate: 开始事务: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, p := range plan {
			if err := writeTable(ctx, tx, p.m, p.rows, upsertFor(p.t)); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migrate: 提交: %w", err)
		}
		return nil
	}

	for _, p := range plan {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migrate: 开始 %s 事务: %w", p.m.name, err)
		}
		if err := writeTable(ctx, tx, p.m, p.rows, upsertFor(p.t)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migrate: 提交 %s: %w", p.m.name, err)
		}
		// 提交后立刻落盘：中断时最多重做「正在写的那张表」（幂等重放）。
		cp.markDone(p.t.name, len(p.rows))
		if err := cp.save(); err != nil {
			return err
		}
	}
	return nil
}

// targetEmpty 判断目标库是否为空（只看我们迁移的业务表）。
func targetEmpty(ctx context.Context, dst *sql.DB) (bool, error) {
	// 只检查业务表：`settings` 由迁移自带默认行（policy_epoch/catalog_epoch），
	// 它永远非空，把它算进来会导致「空库也被判定为非空」。
	business := []string{"models", "users", "roots", "tags", "sources", "jobs", auditTable}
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

// verifyCounts 逐表比对源与目标行数（两个方向共用）。
//
// 增量模式下 audit_events 不能拿"过滤后的源计数"比"目标全量计数"：目标通常本来就
// 有更早的历史行。此时改成同一条件的两侧比对（源 at >= since vs 目标 at >= since），
// 验证的是"该搬的都搬到了"而不是"目标只剩这些"。
func verifyCounts(ctx context.Context, src, dst *sql.DB, dir direction,
	includeSessions bool, since *time.Time) ([]string, error) {
	var problems []string
	for _, t := range tables {
		if t.name == "sessions" && !includeSessions {
			continue
		}
		m := t.mapFor(dir)
		incremental := since != nil && m.source == auditTable
		srcQuery := "SELECT COUNT(*) FROM " + m.source
		dstQuery := "SELECT COUNT(*) FROM " + m.name
		var args []any
		if incremental {
			srcQuery += " WHERE at >= ?"
			dstQuery += " WHERE at >= ?"
			args = append(args, since.UnixMicro())
		}
		var srcCount int
		if err := src.QueryRowContext(ctx, srcQuery, args...).Scan(&srcCount); err != nil {
			if isMissingTable(err) {
				continue // 源库没有这张表
			}
			return nil, fmt.Errorf("migrate: 校验源表 %s: %w", m.source, err)
		}
		var dstCount int
		if err := dst.QueryRowContext(ctx, dstQuery, args...).Scan(&dstCount); err != nil {
			return nil, fmt.Errorf("migrate: 校验目标表 %s: %w", m.name, err)
		}
		if srcCount != dstCount {
			problems = append(problems, fmt.Sprintf("%s: 源 %d vs 目标 %d", m.name, srcCount, dstCount))
		}
	}
	return problems, nil
}

// orphanCheck 是一条外键孤儿检查。
type orphanCheck struct {
	name  string
	query string
}

// orphanChecks 生成孤儿检查；groupTable 是群组表名（两侧不同：user_groups / groups）。
func orphanChecks(groupTable string) []orphanCheck {
	return []orphanCheck{
		{"model_tags(tag)", "SELECT COUNT(*) FROM model_tags mt LEFT JOIN tags t ON t.id=mt.tag_id WHERE t.id IS NULL"},
		{"model_tags(model)", "SELECT COUNT(*) FROM model_tags mt LEFT JOIN models m ON m.id=mt.model_id WHERE m.id IS NULL"},
		{"memberships(user)", "SELECT COUNT(*) FROM memberships mm LEFT JOIN users u ON u.id=mm.user_id WHERE u.id IS NULL"},
		{"memberships(grp)", "SELECT COUNT(*) FROM memberships mm LEFT JOIN " + groupTable + " g ON g.id=mm.group_id WHERE g.id IS NULL"},
		{"models(published)", "SELECT COUNT(*) FROM models m LEFT JOIN model_revisions r ON r.id=m.published_revision_id WHERE m.published_revision_id IS NOT NULL AND r.id IS NULL"},
		{"revisions(model)", "SELECT COUNT(*) FROM model_revisions r LEFT JOIN models m ON m.id=r.model_id WHERE m.id IS NULL"},
	}
}

// runOrphanChecks 执行孤儿检查并追加问题项。
func runOrphanChecks(ctx context.Context, dst *sql.DB, groupTable string, problems []string) ([]string, error) {
	for _, o := range orphanChecks(groupTable) {
		var n int
		if err := dst.QueryRowContext(ctx, o.query).Scan(&n); err != nil {
			return nil, fmt.Errorf("migrate: 校验 %s: %w", o.name, err)
		}
		if n > 0 {
			problems = append(problems, fmt.Sprintf("%s 存在 %d 条孤儿记录", o.name, n))
		}
	}
	return problems, nil
}

// verifyMariaDB 校验正向迁移结果。
func verifyMariaDB(ctx context.Context, src, dst *sql.DB, includeSessions bool, since *time.Time) error {
	problems, err := verifyCounts(ctx, src, dst, toMariaDB, includeSessions, since)
	if err != nil {
		return err
	}
	if problems, err = runOrphanChecks(ctx, dst, "user_groups", problems); err != nil {
		return err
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
	return problemError(problems)
}

// problemError 把校验问题列表转成一个可读错误；没有问题返回 nil。
func problemError(problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("migrate: 校验失败：\n  - %s", strings.Join(problems, "\n  - "))
}

func isMissingTable(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist")
}

func isMissingColumn(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "unknown column")
}

// isDuplicateKey 报告是否为唯一键/主键冲突（用于给出可操作的提示）。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate entry") || // MySQL/MariaDB 1062
		strings.Contains(msg, "unique constraint failed") || // SQLite
		strings.Contains(msg, "primary key constraint failed")
}
