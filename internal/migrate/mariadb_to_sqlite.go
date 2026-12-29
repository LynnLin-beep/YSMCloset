package migrate

// mariadb_to_sqlite.go — 反向迁移（MariaDB → SQLite），回滚路径。
//
// 为什么需要它：ADR 0001 的补充决定里 SQLite 被保留为可配置的备选后端
// （单文件部署、离线环境、tests/parity 的参照实现）。既然能往前迁，就必须能往回搬，
// 否则"迁移失败"没有可执行的退路。
//
// 与正向的差异（都是有意为之）：
//   - **不搬 `model_terms`**：SQLite 侧没有这张表，检索靠 models 上的 FTS5 触发器
//     自动重建索引（词元是 MariaDB 后端的实现细节，不是数据）。
//     校验里用「models_fts 行数 == models 行数」证明触发器真的把索引建起来了。
//   - **外键推迟到 COMMIT**：SQLite 的外键是即时检查的，models ↔ model_revisions
//     互相引用时任何插入顺序都会失败；用 `PRAGMA defer_foreign_keys=ON` 推迟到提交，
//     等价于正向的 SET FOREIGN_KEY_CHECKS=0，但仍然在提交时强制校验。
//   - **一次性事务**：回滚是"整库搬回去"，中断时 SQLite 事务整体回滚，不会留半套数据；
//     因此这里不需要（也不提供）检查点。

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
)

// RunToSQLite 执行反向迁移（MariaDB → SQLite）。
//
// 目标文件不存在时会被创建并应用 SQLite 侧的全部迁移；默认拒绝写入非空目标
// （Force 才允许，且同键数据会冲突失败——建议每次回滚用一个新文件）。
func RunToSQLite(ctx context.Context, cfg Config) (*Report, error) {
	started := time.Now()
	if cfg.FromDSN == "" || cfg.ToSQLitePath == "" {
		return nil, fmt.Errorf("migrate: 反向迁移需要源 MariaDB DSN（--db-dsn）与目标 SQLite 路径（--to）")
	}
	if cfg.CheckpointPath != "" {
		return nil, fmt.Errorf("migrate: 反向迁移不支持 --checkpoint：回滚是一次性整库搬运，" +
			"中断时 SQLite 事务会整体回滚，直接用同一个 --to 重跑即可")
	}
	since, err := parseSince(cfg.Since)
	if err != nil {
		return nil, err
	}

	// 源：只读使用，不要用 mariadb.Open（那会顺手在源库上跑 schema 迁移）。
	src, err := sql.Open("mysql", cfg.FromDSN)
	if err != nil {
		return nil, fmt.Errorf("migrate: 打开源库: %w", err)
	}
	defer src.Close()
	if err := src.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("migrate: 连接源 MariaDB 失败: %w", err)
	}

	report := &Report{}
	report.Warnings = append(report.Warnings,
		"未迁移 sessions：回滚后用户需重新登录（加 --include-sessions 可迁移）")
	report.Warnings = append(report.Warnings,
		"未迁移 model_terms：SQLite 侧没有该表，检索索引由 models 上的 FTS5 触发器自动重建（不丢数据）")
	if since != nil {
		report.Warnings = append(report.Warnings,
			fmt.Sprintf("--since %s 只对 append-only 表 %s 生效（按 at 过滤），其余表仍全量重放；"+
				"这不是 CDC：源库的 UPDATE/DELETE 不会被同步", since.Format(time.RFC3339), auditTable))
	}

	plan, err := readPlan(ctx, src, toSQLite, cfg.IncludeSessions, since, nil, report, cfg.AllowUnmapped)
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		// dry-run 不碰目标文件：连目标库都不该被创建。
		report.Duration = time.Since(started)
		return report, nil
	}
	normalizeForSQLite(plan)

	// 目标：先让 SQLite 适配器建库并应用迁移（schema 的唯一所有者），再用裸连接批量写入。
	if boot, err := sqlite.Open(cfg.ToSQLitePath); err != nil {
		return nil, fmt.Errorf("migrate: 初始化目标 SQLite 库: %w", err)
	} else if err := boot.Close(); err != nil {
		return nil, fmt.Errorf("migrate: 关闭目标 SQLite 库: %w", err)
	}

	dst, err := openSQLiteWrite(cfg.ToSQLitePath)
	if err != nil {
		return nil, err
	}
	defer dst.Close()

	if !cfg.Force {
		empty, err := targetEmpty(ctx, dst)
		if err != nil {
			return nil, err
		}
		if !empty {
			return nil, fmt.Errorf("migrate: 目标 SQLite 库非空（%s）；回滚会覆盖同键数据。"+
				"推荐换一个新路径；确认要写入请加 --force", cfg.ToSQLitePath)
		}
	}
	if err := writePlanSQLite(ctx, dst, plan, since != nil); err != nil {
		return nil, err
	}
	reportWriteCounts(report, plan)

	// 物化组头是派生事实，只搬 base 列、在目标侧重算（与正向同理，见 sqlite_to_mariadb.go）。
	if _, err := sqlite.RecomputeGroupHeads(ctx, dst); err != nil {
		return nil, fmt.Errorf("migrate: 重算组头: %w", err)
	}

	// 校验：逐表计数 + 孤儿 + FTS 行数。
	if err := verifySQLite(ctx, src, dst, cfg.IncludeSessions, since, report); err != nil {
		return nil, err
	}
	report.Duration = time.Since(started)
	return report, nil
}

// normalizeForSQLite 把驱动返回的 []byte 文本还原成 string。
//
// 必须做：go-sql-driver 把 VARCHAR/TEXT 一律读成 []byte，直接绑定进 SQLite 会按 BLOB
// 落库，而 TEXT 列的 BLOB 值在比较时**不等于**任何 TEXT（列亲和性不会转换 BLOB）。
// 后果不是"读不出来"而是更隐蔽的"约束失效"：settings 的默认行撞不上主键，
// 于是 upsert 变成追加重复行。二进制列（见 binaryColumns）保持 []byte。
func normalizeForSQLite(plan []plannedTable) {
	for i := range plan {
		m := plan[i].m
		for r := range plan[i].rows {
			for c := range m.cols {
				b, ok := plan[i].rows[r][c].([]byte)
				if !ok || isBinaryColumn(plan[i].t.name, m.cols[c].source) {
					continue
				}
				plan[i].rows[r][c] = string(b)
			}
		}
	}
}

// binaryColumns 记录 SQLite 侧确实是 BLOB 的列（键是 MariaDB 表名）。
var binaryColumns = map[string]bool{
	"sessions.token_hash": true,
}

// isBinaryColumn 报告 MariaDB 侧的该列是否应保持 []byte。
func isBinaryColumn(table, column string) bool {
	return binaryColumns[table+"."+column]
}

// openSQLiteWrite 打开目标 SQLite 文件用于批量写入（与适配器同样的 pragma 约定）。
func openSQLiteWrite(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("migrate: 解析目标路径 %q: %w", path, err)
	}
	u := url.URL{
		Scheme:   "file",
		Path:     abs,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("migrate: 打开目标 SQLite %q: %w", abs, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: 连接目标 SQLite %q: %w", abs, err)
	}
	return db, nil
}

// writePlanSQLite 在单个事务里写入全部表。
//
// idempotent 为 true 时用 ON CONFLICT DO UPDATE 全列覆盖（续跑/增量追加时同一行可能写过）；
// 否则用普通 INSERT，冲突就报错——回滚目标默认是空库，冲突说明写错了库。
func writePlanSQLite(ctx context.Context, dst *sql.DB, plan []plannedTable, idempotent bool) error {
	tx, err := dst.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migrate: 开始事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// models.published_revision_id ↔ model_revisions.model_id 互相引用：
	// 推迟到 COMMIT 再检查，提交时仍然强制校验（失败即整体回滚）。
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys = ON"); err != nil {
		return fmt.Errorf("migrate: 推迟外键检查: %w", err)
	}
	for _, p := range plan {
		var upsert upsertClause
		if idempotent || p.t.upsert {
			upsert = sqliteUpsert
		}
		if err := writeTable(ctx, tx, p.m, p.rows, upsert); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate: 提交（外键或唯一键冲突）: %w", err)
	}
	return nil
}

// verifySQLite 校验反向迁移结果。
func verifySQLite(ctx context.Context, src, dst *sql.DB, includeSessions bool,
	since *time.Time, report *Report) error {
	problems, err := verifyCounts(ctx, src, dst, toSQLite, includeSessions, since)
	if err != nil {
		return err
	}
	if problems, err = runOrphanChecks(ctx, dst, "groups", problems); err != nil {
		return err
	}
	// FTS 行数 == models 行数：证明 0002 的触发器把索引建起来了（否则回滚后检索是瞎的）。
	var models, fts int
	if err := dst.QueryRowContext(ctx,
		"SELECT (SELECT COUNT(*) FROM models), (SELECT COUNT(*) FROM models_fts)").Scan(&models, &fts); err != nil {
		return fmt.Errorf("migrate: 校验 FTS 索引: %w", err)
	}
	report.FTSRows = fts
	if fts != models {
		problems = append(problems, fmt.Sprintf("models_fts 有 %d 行，models 有 %d 行（检索索引与目录脱节）", fts, models))
	}
	// 物化组头：迁移后重算过，这里断言它确实收敛。
	if headDrift, err := sqlite.GroupHeadMismatches(ctx, dst); err != nil {
		return fmt.Errorf("migrate: 校验组头: %w", err)
	} else if headDrift > 0 {
		problems = append(problems, fmt.Sprintf("%d 行物化组头与现算不一致（重算未收敛）", headDrift))
	}
	if len(problems) > 0 {
		return problemError(problems)
	}
	return nil
}
