package mariadb

import (
	"context"
	"database/sql"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

// TestMigrationsReplayTwice 把每条迁移正文**连续执行两遍**，要求两遍都成功。
//
// 为什么必须测"重放"而不是"跑一次"：MariaDB 的 DDL 隐式提交，`applyMigration` 是
// 「先执行正文、再写 schema_migrations」，两步不可能同事务。只要第一步成功、第二步失败
// （进程在启动窗口被杀、连接抖动、两个实例同时首次启动抢那一行），下次启动就会重放
// 同一段正文。此时若正文不是幂等的，Open 会**永久失败**：服务起不来，只能手工补版本行。
//
// 真实事故：0002 的 `ADD KEY` 少了 IF NOT EXISTS，重放报
// `ERROR 1061 (42000): Duplicate key name 'idx_sources_relpath'`。其余迁移都写了
// IF NOT EXISTS，只有这一条漏了——"只差一个词"的幂等缺口只有自动重放能长期守住。
//
// 注意：这里只执行正文、不写版本表，正是为了让"最坏情况"（正文跑过但版本没记）
// 成为一等公民。
func TestMigrationsReplayTwice(t *testing.T) {
	userDSN, adminDSN := testDSNs(t)
	admin := adminPool(t, adminDSN)
	name := uniqueDBName()
	createTestDB(t, admin, name, userDSN)
	t.Cleanup(func() {
		dropTestDB(t, admin, name, userDSN)
		_ = admin.Close()
	})

	pool, err := sql.Open("mysql", dsnForDB(t, userDSN, name))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	ctx := context.Background()
	if err := ensureMigrationTable(ctx, pool); err != nil {
		t.Fatalf("ensureMigrationTable: %v", err)
	}
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	if len(migrations) < 2 {
		t.Fatalf("迁移只有 %d 条，用例前提不成立", len(migrations))
	}

	for _, m := range migrations {
		stmts, err := splitStatements(m.body)
		if err != nil {
			t.Fatalf("splitStatements(%s): %v", m.name, err)
		}
		for pass := 1; pass <= 2; pass++ {
			for i, stmt := range stmts {
				if _, err := pool.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("%s 第 %d 遍、第 %d 条失败（重跑不幂等 ⇒ 重启后 Open 永久失败）: %v\n语句: %s",
						m.name, pass, i+1, err, stmt)
				}
			}
		}
	}

	// 两遍之后 schema 仍可用：任取一条迁移依赖的对象验证一下（索引是 0002 的产物）。
	var n int
	if err := pool.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND index_name = 'idx_sources_root_relpath'`).Scan(&n); err != nil {
		t.Fatalf("query statistics: %v", err)
	}
	if n == 0 {
		t.Fatal("重放后 0002 的索引不见了")
	}
}
