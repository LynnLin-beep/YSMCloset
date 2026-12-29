package mariadb

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
)

// 0007_models_head_desc 的两条性质：
//
//  1. **索引形状**：`(is_group_head, updated_at DESC, id ASC, group_version_count)`——
//     混合定序必须变成索引的物理顺序，否则 ORDER BY 只能 filesort；
//  2. **计划真的用上它**：带 `ORDER BY updated_at DESC, id ASC LIMIT ?` 的组头查询
//     不得出现 `Using filesort`。
//
// 为什么第 2 条不能省（只断言 schema 是不够的）：索引建对了但优化器没选它（统计信息
// 漂了、代价估算偏好别的键）时，SQL 与 schema 都没变，只有耗时变了——那正是最难看出来的
// 退化。这条查询在写后重建里每次未命中都要跑一次，50k×2 实测 18.5–32.8 ms（filesort
// 25k 行）vs 0.33–0.47 ms（索引序取 251 行即止）。
func TestMigration0007HeadDescIndex(t *testing.T) {
	db := openTestDB(t)

	// ① 形状：列序 + 降序方向 + 覆盖列。
	type col struct {
		name      string
		collation string // "A" 升序 / "D" 降序
	}
	var got []col
	err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rows, err := mtx.q.QueryContext(ctx,
			`SELECT column_name, COALESCE(collation, 'A')
			   FROM information_schema.statistics
			  WHERE table_schema = DATABASE() AND table_name = 'models'
			    AND index_name = 'idx_models_head_desc'
			  ORDER BY seq_in_index`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c col
			if err := rows.Scan(&c.name, &c.collation); err != nil {
				return err
			}
			got = append(got, c)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("读索引定义: %v", err)
	}
	want := []col{
		{"is_group_head", "A"},
		{"updated_at", "D"},
		{"id", "A"},
		{"group_version_count", "A"},
	}
	if len(got) != len(want) {
		t.Fatalf("索引列数 = %d, want %d（%+v）", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 列 = %+v, want %+v（整棵：%+v）", i+1, got[i], want[i], got)
		}
	}

	// ② 计划：这条 SQL 正是 resolveGroupHeads 的 limit>0 分支。
	explain := `EXPLAIN SELECT m.id, m.group_version_count, m.updated_at
	              FROM models m WHERE m.is_group_head = 1
	             ORDER BY m.updated_at DESC, m.id ASC LIMIT ?`
	var extra string
	err = withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rows, err := mtx.q.QueryContext(ctx, explain, 251)
		if err != nil {
			return err
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			return err
		}
		for rows.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return err
			}
			for i, name := range cols {
				if strings.EqualFold(name, "Extra") {
					extra += vals[i].String + " "
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	if strings.Contains(extra, "Using filesort") {
		t.Fatalf("组头定序查询仍在 filesort（Extra=%q）：\n"+
			"降序索引没被用上——重建里这条查询会回到 18–33 ms（用上是 0.3–0.5 ms）", extra)
	}
	if !strings.Contains(extra, "Using index") {
		t.Logf("提示：Extra=%q 不含 \"Using index\"（覆盖索引没命中，会多 25k 次回表）", extra)
	}
}

// TestMigration0007Idempotent：迁移是 `ADD KEY IF NOT EXISTS`，重跑不得报错
// （存量库升级与本机手改过 schema 的库都会重跑）。
func TestMigration0007Idempotent(t *testing.T) {
	db := openTestDB(t)
	body, err := migrationFS.ReadFile("migrations/0007_models_head_desc.sql")
	if err != nil {
		t.Fatalf("读迁移: %v", err)
	}
	stmts, err := splitStatements(string(body))
	if err != nil {
		t.Fatalf("拆语句: %v", err)
	}
	for i := 0; i < 2; i++ { // 跑两遍
		for _, stmt := range stmts {
			if _, err := db.sql.ExecContext(context.Background(), stmt); err != nil {
				t.Fatalf("第 %d 遍执行失败: %v\n%s", i+1, err, stmt)
			}
		}
	}
	var n int
	if err := db.sql.QueryRowContext(context.Background(),
		`SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics
		  WHERE table_schema = DATABASE() AND table_name = 'models'
		    AND index_name = 'idx_models_head_desc'`).Scan(&n); err != nil {
		t.Fatalf("数索引: %v", err)
	}
	if n != 1 {
		t.Fatalf("idx_models_head_desc 出现 %d 次, want 1（迁移必须幂等）", n)
	}
}
