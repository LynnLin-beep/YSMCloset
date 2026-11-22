package mariadb

import (
	"context"
	"database/sql"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 本文件与 sqlite 版 group_tags_test.go 逐条对应（同一套断言、同一份数据形状），
// 钉住「组级标签索引」（model_group_tags）的三件事：
//
//  1. 迁移回填：只跑到 0004 的旧库升级后，索引恰好等于由 model_tags **现算**的组标签集，
//     且重跑迁移正文不会多出行（回填幂等）。
//  2. 写入维护：加/删标签、改组、未分组模型，索引与分面计数同步（不是"每个版本一行"）。
//  3. 不变量：随机 20 次「加/删标签 + 改组」后，索引与
//     `SELECT DISTINCT 组键, tag_id FROM model_tags JOIN models` **集合相等**。
//
// 方言差异只出现在 SQL 文本里（CONCAT vs '||'、INSERT ... ON DUPLICATE KEY vs OR IGNORE），
// 断言与语义必须逐条相同——否则「组标签索引」就成了两套实现。

// groupTagPairs 读出 model_group_tags 的全部 (组键, 标签) 对，排序后返回（集合语义）。
func groupTagPairs(t *testing.T, q querier) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(),
		`SELECT group_key, tag_id FROM model_group_tags`)
	if err != nil {
		t.Fatalf("read model_group_tags: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var key, tag string
		if err := rows.Scan(&key, &tag); err != nil {
			t.Fatalf("scan model_group_tags: %v", err)
		}
		out = append(out, key+"\x00"+tag)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate model_group_tags: %v", err)
	}
	sort.Strings(out)
	return out
}

// derivedGroupTagPairs 由 model_tags 现算「每个组应有的标签集」。
//
// 这里是测试里**故意重写一份**组键表达式（而不是调用 groupKeySQL）：它是独立于实现的
// 口径真源，实现如果把表达式改错，这条断言才会红——两边共用同一个函数就测不出漂移。
func derivedGroupTagPairs(t *testing.T, q querier) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(),
		`SELECT DISTINCT COALESCE(m.group_id, CONCAT('model:', m.id)), mt.tag_id
		   FROM model_tags mt JOIN models m ON m.id = mt.model_id`)
	if err != nil {
		t.Fatalf("derive group tags: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var key, tag string
		if err := rows.Scan(&key, &tag); err != nil {
			t.Fatalf("scan derived group tags: %v", err)
		}
		out = append(out, key+"\x00"+tag)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate derived group tags: %v", err)
	}
	sort.Strings(out)
	return out
}

// assertGroupTagIndexMatches 断言索引与现算集合**逐条相等**（不是包含）。
func assertGroupTagIndexMatches(t *testing.T, q querier) {
	t.Helper()
	got := groupTagPairs(t, q)
	want := derivedGroupTagPairs(t, q)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("model_group_tags 与现算集合不等：\n got  = %v\n want = %v\n"+
			"（索引是派生数据；不等说明有一条写 model_tags/group_id 的路径没维护它）", got, want)
	}
}

// groupTagSet 返回某个组键在索引里的标签集合（排序）。
func groupTagSet(t *testing.T, q querier, groupKey string) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(),
		`SELECT tag_id FROM model_group_tags WHERE group_key = ? ORDER BY tag_id ASC`, groupKey)
	if err != nil {
		t.Fatalf("read group tags of %q: %v", groupKey, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			t.Fatalf("scan group tag: %v", err)
		}
		out = append(out, tag)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate group tags: %v", err)
	}
	return out
}

// ---- 迁移：旧库升级 + 回填幂等 -----------------------------------------

// TestGroupTagsMigrationBackfill 造一个"只有 0001–0004"的旧库，写入分组与标签，
// 再 Open（应用 0005）：
//
//   - 表出现，且行数 == `COUNT(*) FROM (SELECT DISTINCT 组键, tag_id …)`；
//   - 逐条集合相等（不只是行数相等：行数对但键错了同样是坏数据）；
//   - 重跑 0005 正文不重复（回填 SQL 幂等）。
//
// 为什么不用适配器造数据：适配器的写路径已经会维护索引，那样测的就是"新库自带索引"，
// 而迁移要证明的是**存量数据**能被回填出来。
func TestGroupTagsMigrationBackfill(t *testing.T) {
	dsn, _, _ := openRawTestDB(t)
	seedPreGroupTagsDB(t, dsn)

	// 旧库状态：表还不存在（否则下面的"升级后出现"就是空断言）。
	old := openRawMySQL(t, dsn)
	var tables int
	if err := old.QueryRow(`SELECT COUNT(*) FROM information_schema.tables
	                         WHERE table_schema = DATABASE() AND table_name = 'model_group_tags'`).Scan(&tables); err != nil {
		t.Fatalf("probe table: %v", err)
	}
	if tables != 0 {
		t.Fatalf("旧库里已经有 model_group_tags（%d 张），fixture 没有复现升级前状态", tables)
	}
	old.Close()

	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("Open（应用 0005）: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// 1. 行数 == 现算的 DISTINCT 行数。
	var gotRows, wantRows int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_group_tags`).Scan(&gotRows); err != nil {
		t.Fatalf("count model_group_tags: %v", err)
	}
	if err := db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (SELECT DISTINCT COALESCE(m.group_id, CONCAT('model:', m.id)), mt.tag_id
		                         FROM model_tags mt JOIN models m ON m.id = mt.model_id) d`).Scan(&wantRows); err != nil {
		t.Fatalf("count distinct group tags: %v", err)
	}
	if gotRows != wantRows {
		t.Fatalf("回填行数 = %d, want %d", gotRows, wantRows)
	}
	// 2. 集合相等（键也要对）。
	assertGroupTagIndexMatches(t, db.sql)

	// 3. 回填覆盖了三类键：有组（两个版本合并成一组）、未分组（model:<id>）。
	for _, tc := range []struct {
		key  string
		want []string
	}{
		// 有组的收敛键是 group_id（fixture 里手写的 mg_alpha/mg_beta），
		// 未分组才是 model:<id>——这正是 groupKeyExpr 的两个分支。
		{"mg_alpha", []string{"tag_both", "tag_only_a0"}},
		{"mg_beta", []string{"tag_both", "tag_only_b0"}},
		{"model:solo", []string{"tag_both", "tag_only_solo"}},
	} {
		if got := groupTagSet(t, db.sql, tc.key); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("回填后 %q 的标签集 = %v, want %v", tc.key, got, tc.want)
		}
	}

	// 4. 重跑 0005 正文：行数与集合都不变（ON DUPLICATE KEY UPDATE 幂等）。
	body := migrationBody(t, 5)
	for i := 0; i < 2; i++ {
		stmts, err := splitStatements(body)
		if err != nil {
			t.Fatalf("split migration body: %v", err)
		}
		for _, stmt := range stmts {
			if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("重跑 0005（第 %d 次）: %v", i+1, err)
			}
		}
	}
	var rerun int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_group_tags`).Scan(&rerun); err != nil {
		t.Fatalf("count after rerun: %v", err)
	}
	if rerun != gotRows {
		t.Fatalf("重跑迁移后行数 = %d, want %d（回填必须幂等）", rerun, gotRows)
	}
	assertGroupTagIndexMatches(t, db.sql)
}

// seedPreGroupTagsDB 手工建一个"0005 之前"的库：逐条执行 v<5 的迁移正文并记录版本，
// 然后用**纯 SQL** 写入分组与标签（那时还没有索引维护路径，这就是真实旧库的形状）。
func seedPreGroupTagsDB(t *testing.T, dsn string) {
	t.Helper()
	pool := openRawMySQL(t, dsn)
	defer pool.Close()

	if _, err := pool.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT NOT NULL PRIMARY KEY, applied_at BIGINT NOT NULL
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migrations {
		if m.version >= 5 {
			continue
		}
		stmts, err := splitStatements(m.body)
		if err != nil {
			t.Fatalf("split %s: %v", m.name, err)
		}
		for _, stmt := range stmts {
			if _, err := pool.Exec(stmt); err != nil {
				t.Fatalf("apply %s: %v", m.name, err)
			}
		}
		if _, err := pool.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, micro(testNow)); err != nil {
			t.Fatalf("record %s: %v", m.name, err)
		}
	}
	const seed = `
		INSERT INTO roots (id, path, created_at) VALUES ('root', '/library', 1);
		INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at) VALUES
			('src-a10', 'root', 'Alpha_1.0.ysm', 'file', 'active', 1, 1),
			('src-a11', 'root', 'Alpha_1.1.ysm', 'file', 'active', 1, 1),
			('src-b10', 'root', 'Beta_1.0.ysm',  'file', 'active', 1, 1),
			('src-solo', 'root', 'Solo.ysm',     'file', 'active', 1, 1);
		INSERT INTO model_groups (id, group_key, title, manual, created_at) VALUES
			('mg_alpha', 'alpha', 'Alpha', 0, 1),
			('mg_beta',  'beta',  'Beta',  0, 1);
		INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at, group_id) VALUES
			('a-1.0', 'src-a10', 'Alpha_1.0', 'alpha 1.0', 'published', 1, 1, 'mg_alpha'),
			('a-1.1', 'src-a11', 'Alpha_1.1', 'alpha 1.1', 'published', 2, 2, 'mg_alpha'),
			('b-1.0', 'src-b10', 'Beta_1.0',  'beta 1.0',  'published', 3, 3, 'mg_beta'),
			('solo',  'src-solo', 'Solo',     'solo',      'published', 4, 4, NULL);
		INSERT INTO tags (id, type, name, canonical, created_at) VALUES
			('tag_both',      'custom', 'Both',     'both',     1),
			('tag_only_a0',   'custom', 'OnlyA0',   'onlya0',   1),
			('tag_only_b0',   'custom', 'OnlyB0',   'onlyb0',   1),
			('tag_only_solo', 'custom', 'OnlySolo', 'onlysolo', 1);
		-- tag_both 挂在 alpha 的两个版本上：回填必须把它折成**一组一行**。
		INSERT INTO model_tags (model_id, tag_id) VALUES
			('a-1.0', 'tag_both'), ('a-1.0', 'tag_only_a0'),
			('a-1.1', 'tag_both'),
			('b-1.0', 'tag_both'), ('b-1.0', 'tag_only_b0'),
			('solo',  'tag_both'), ('solo',  'tag_only_solo');
	`
	if _, err := pool.Exec(seed); err != nil {
		t.Fatalf("seed old db: %v", err)
	}
}

// openRawMySQL 用测试库的 DSN 打开一条原始连接（造旧库与核对索引用）。
func openRawMySQL(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	pool, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open raw mysql: %v", err)
	}
	if err := pool.Ping(); err != nil {
		t.Fatalf("ping raw mysql: %v", err)
	}
	return pool
}

// migrationBody 取出某个版本的迁移正文（测试里直接重跑它，模拟"迁移重跑"）。
func migrationBody(t *testing.T, version int) string {
	t.Helper()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migrations {
		if m.version == version {
			return m.body
		}
	}
	t.Fatalf("migration %d not found", version)
	return ""
}

// ---- 写入维护与分面口径 -------------------------------------------------

// groupTagsFixture 是「组标签索引」专用数据集（4 个模型 / 2 组 / 1 个未分组）：
//
//	alpha: a-1.0(tag_only_a0, tag_shared) a-1.1(tag_shared)
//	beta:  b-1.0(tag_only_b0, tag_shared)
//	solo:  (tag_only_solo, tag_shared)   -- 未分组，组键 model:solo
//
// 分面口径下三个 tag_shared 各数 1 组（共 3 组），按版本会是 4。
type groupTagsFixture struct {
	db       *DB
	groupA   domain.ModelGroupID
	groupB   domain.ModelGroupID
	onlyA0   domain.TagID
	onlyB0   domain.TagID
	onlySolo domain.TagID
	shared   domain.TagID
	fresh    domain.TagID

	alphaKey, betaKey, soloKey string
	alphaIdx, betaIdx, soloIdx string
}

func newGroupTagsFixture(t *testing.T) *groupTagsFixture {
	t.Helper()
	f := &groupTagsFixture{
		db:       openTestDB(t),
		groupA:   "mg_alpha",
		groupB:   "mg_beta",
		onlyA0:   "tag_only_a0",
		onlyB0:   "tag_only_b0",
		onlySolo: "tag_only_solo",
		shared:   "tag_shared",
		fresh:    "tag_fresh",
		alphaKey: "alpha",
		betaKey:  "beta",
		soloKey:  "model:solo",
	}
	ctx := context.Background()
	err := f.db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, tg := range []domain.Tag{
			{ID: f.onlyA0, Type: domain.TagCustom, Name: "OnlyA0", Canonical: "onlya0"},
			{ID: f.onlyB0, Type: domain.TagCustom, Name: "OnlyB0", Canonical: "onlyb0"},
			{ID: f.onlySolo, Type: domain.TagCustom, Name: "OnlySolo", Canonical: "onlysolo"},
			{ID: f.shared, Type: domain.TagCustom, Name: "Shared", Canonical: "shared"},
			{ID: f.fresh, Type: domain.TagCustom, Name: "Fresh", Canonical: "fresh"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		seeds := []struct {
			id, name, groupKey, label string
			sort                      int64
			tags                      []domain.TagID
			sec                       int
		}{
			{"a-1.0", "Alpha_1.0", f.alphaKey, "1.0", 1_000_000, []domain.TagID{f.onlyA0, f.shared}, 0},
			{"a-1.1", "Alpha_1.1", f.alphaKey, "1.1", 1_100_000, []domain.TagID{f.shared}, 1},
			{"b-1.0", "Beta_1.0", f.betaKey, "1.0", 1_000_000, []domain.TagID{f.onlyB0, f.shared}, 2},
			{"solo", "Solo", "", "", 0, []domain.TagID{f.onlySolo, f.shared}, 3},
		}
		for _, s := range seeds {
			id := domain.ModelID(s.id)
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + s.id), RootID: "root", RelPath: s.id,
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			if _, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: s.name, SearchKey: normalizeKey(s.name),
				State:     domain.ModelPublished,
				CreatedAt: testNow.Add(minutes(s.sec)), UpdatedAt: testNow.Add(minutes(s.sec)),
			}); err != nil {
				return err
			}
			if s.groupKey != "" {
				if err := tx.Models().AssignGroup(ctx, id, s.groupKey, s.name, s.label, s.sort,
					testNow.Add(minutes(s.sec))); err != nil {
					return err
				}
			}
			if len(s.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, id, 1,
					domain.MetadataPatch{AddTags: s.tags}, testNow.Add(minutes(s.sec))); err != nil {
					return err
				}
			}
		}
		// 组的实现 id 由组键派生（不是 fixture 编的）：经 Ensure 读回来，
		// 后面的 AssignMembers 才能按真实 id 定位。
		for _, g := range []struct {
			key string
			dst *domain.ModelGroupID
		}{{f.alphaKey, &f.groupA}, {f.betaKey, &f.groupB}} {
			group, err := tx.Groups().Ensure(ctx, g.key, g.key, testNow)
			if err != nil {
				return err
			}
			*g.dst = group.ID
		}
		// 索引里的键是**收敛键**：有组时就是 group_id（不是组键字符串），
		// 未分组时是 model:<id>（见 search.go 的 groupKeyExpr）。
		f.alphaIdx = string(f.groupA)
		f.betaIdx = string(f.groupB)
		f.soloIdx = ungroupedKey("solo")
		return nil
	})
	if err != nil {
		t.Fatalf("group tags fixture: %v", err)
	}
	return f
}

func (f *groupTagsFixture) vis() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-1",
		Role:         domain.RoleViewer,
		PolicyEpoch:  3,
		CatalogEpoch: 5,
	}
}

// addTags 给某个版本加标签（expected row_version 由 fixture 自己跟踪）。
func (f *groupTagsFixture) addTags(t *testing.T, modelID domain.ModelID, tags ...domain.TagID) {
	t.Helper()
	f.patch(t, modelID, domain.MetadataPatch{AddTags: tags})
}

func (f *groupTagsFixture) removeTags(t *testing.T, modelID domain.ModelID, tags ...domain.TagID) {
	t.Helper()
	f.patch(t, modelID, domain.MetadataPatch{RemoveTags: tags})
}

func (f *groupTagsFixture) patch(t *testing.T, modelID domain.ModelID, patch domain.MetadataPatch) {
	t.Helper()
	// row_version 必须在事务外读：SQLite 池只有 1 条连接，事务未结束时旁路用 db.sql 会自锁。
	expected := f.rowVersion(t, modelID)
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, modelID, expected, patch, testNow)
		return err
	}); err != nil {
		t.Fatalf("PatchMetadata(%s, %+v): %v", modelID, patch, err)
	}
}

func (f *groupTagsFixture) rowVersion(t *testing.T, modelID domain.ModelID) int64 {
	t.Helper()
	var v int64
	if err := f.db.sql.QueryRowContext(context.Background(),
		`SELECT row_version FROM models WHERE id = ?`, modelID).Scan(&v); err != nil {
		t.Fatalf("read row_version of %s: %v", modelID, err)
	}
	return v
}

// facet 返回默认检索下某个自定义分面的计数（不在此分面时返回 0）。
func (f *groupTagsFixture) facet(t *testing.T, tagID domain.TagID) int {
	t.Helper()
	var res *domain.SearchResult
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, f.vis(), domain.SearchSpec{Limit: 10})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return facetCount(res.Facets.Custom, tagID)
}

// TestGroupTagIndexAddTagCountsOncePerGroup 钉住「加标签 → 分面 +1（组数），不是 +版本数」。
func TestGroupTagIndexAddTagCountsOncePerGroup(t *testing.T) {
	f := newGroupTagsFixture(t)

	if got := f.facet(t, f.shared); got != 3 {
		t.Fatalf("shared facet = %d, want 3（alpha/beta/solo 三组）", got)
	}
	if got := f.facet(t, f.fresh); got != 0 {
		t.Fatalf("fresh facet = %d, want 0（还没有任何版本持有它）", got)
	}

	// 加到 alpha 的一个版本上 ⇒ 该组 1 行。
	f.addTags(t, "a-1.0", f.fresh)
	if got := f.facet(t, f.fresh); got != 1 {
		t.Fatalf("fresh facet after one version = %d, want 1（按组计数）", got)
	}
	// 再加到同组另一个版本上 ⇒ 仍是 1（不是 2）。
	f.addTags(t, "a-1.1", f.fresh)
	if got := f.facet(t, f.fresh); got != 1 {
		t.Fatalf("fresh facet after two versions in one group = %d, want 1（同组多版本只算一组）", got)
	}
	if got := groupTagSet(t, f.db.sql, f.alphaIdx); !containsAll(got, f.fresh) {
		t.Fatalf("alpha 索引标签集 = %v, want 含 %s", got, f.fresh)
	}
	if got := groupTagSet(t, f.db.sql, f.betaIdx); containsAll(got, f.fresh) {
		t.Fatalf("beta 索引标签集 = %v, 不该含 %s", got, f.fresh)
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// TestGroupTagIndexRemoveLastHolderZeroesFacet 钉住「从组里唯一持有该标签的版本上移除 →
// 分面归零」：删的是版本行，索引必须跟着收缩，否则徽标会指向一个筛不出来的组。
func TestGroupTagIndexRemoveLastHolderZeroesFacet(t *testing.T) {
	f := newGroupTagsFixture(t)

	if got := f.facet(t, f.onlyA0); got != 1 {
		t.Fatalf("onlyA0 facet = %d, want 1", got)
	}
	f.removeTags(t, "a-1.0", f.onlyA0)
	if got := f.facet(t, f.onlyA0); got != 0 {
		t.Fatalf("onlyA0 facet after removing the only holder = %d, want 0", got)
	}
	if got := groupTagSet(t, f.db.sql, f.alphaIdx); containsAll(got, f.onlyA0) {
		t.Fatalf("alpha 索引标签集 = %v, 不该再含 %s", got, f.onlyA0)
	}

	// 同一组还有另一个版本持有 shared：删掉 a-1.0 上的那份，组计数不变（并集语义）。
	f.removeTags(t, "a-1.0", f.shared)
	if got := f.facet(t, f.shared); got != 3 {
		t.Fatalf("shared facet = %d, want 3（a-1.1 仍持有 shared，组不减少）", got)
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// TestGroupTagIndexFollowsGroupMoves 钉住「拆分/并入组后两个组都正确」：
// 管理端的 AssignMembers 直接写 models.group_id（不经过 AssignGroup），
// 它同样是索引的维护入口——否则旧组会留下不存在的标签、新组会缺标签。
func TestGroupTagIndexFollowsGroupMoves(t *testing.T) {
	f := newGroupTagsFixture(t)

	f.addTags(t, "a-1.0", f.fresh)
	f.addTags(t, "a-1.1", f.fresh) // fresh 在 alpha 的两个版本上 ⇒ 1 组
	if got := f.facet(t, f.fresh); got != 1 {
		t.Fatalf("fresh facet = %d, want 1", got)
	}

	// 把 a-1.1 拆到 beta：旧组（alpha）仍有 a-1.0 持有 fresh，新组（beta）多了一个持有者
	// ⇒ 两个组各 1 行，分面从 1 变成 2。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Groups().AssignMembers(ctx, f.groupB, []domain.ModelID{"a-1.1"}, true, testNow)
	}); err != nil {
		t.Fatalf("AssignMembers: %v", err)
	}
	if got := f.facet(t, f.fresh); got != 2 {
		t.Fatalf("fresh facet after split = %d, want 2（旧组仍持有 + 新组新增）", got)
	}
	if got := groupTagSet(t, f.db.sql, f.betaIdx); !containsAll(got, f.fresh) {
		t.Fatalf("beta 索引标签集 = %v, want 含 %s（新组必须补上）", got, f.fresh)
	}

	// 再把 alpha 里唯一的持有者 a-1.0 也移进 beta：alpha 不再持有 fresh（旧组减少）。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Groups().AssignMembers(ctx, f.groupB, []domain.ModelID{"a-1.0"}, true, testNow)
	}); err != nil {
		t.Fatalf("AssignMembers: %v", err)
	}
	if got := f.facet(t, f.fresh); got != 1 {
		t.Fatalf("fresh facet after merge = %d, want 1（只剩 beta 一组）", got)
	}
	if got := groupTagSet(t, f.db.sql, f.alphaIdx); containsAll(got, f.fresh) {
		t.Fatalf("alpha 索引标签集 = %v, 不该再含 %s（旧组必须收缩）", got, f.fresh)
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// TestGroupTagIndexUngroupedKey 钉住未分组模型的组键是 model:<id>：
// 它没有被收敛成某个组，但分面同样要能数到它（且键与 groupKeyExpr 完全一致）。
func TestGroupTagIndexUngroupedKey(t *testing.T) {
	f := newGroupTagsFixture(t)

	if got := groupTagSet(t, f.db.sql, "model:solo"); !reflect.DeepEqual(got,
		[]string{string(f.onlySolo), string(f.shared)}) {
		t.Fatalf("model:solo 索引标签集 = %v, want [%s %s]", got, f.onlySolo, f.shared)
	}
	if got := f.facet(t, f.onlySolo); got != 1 {
		t.Fatalf("onlySolo facet = %d, want 1（未分组模型自成一组）", got)
	}
	// 未分组模型改用 AssignGroup 并入 alpha 后，旧的 model:<id> 行必须消失、
	// 新组补上它的标签（otherwise 同一标签会在两个键下各数一次）。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "solo", f.alphaKey, "Alpha", "", 0, testNow)
	}); err != nil {
		t.Fatalf("AssignGroup(solo→alpha): %v", err)
	}
	if got := groupTagSet(t, f.db.sql, "model:solo"); len(got) != 0 {
		t.Fatalf("model:solo 索引标签集 = %v, want 空（已并入 alpha）", got)
	}
	if got := groupTagSet(t, f.db.sql, f.alphaIdx); !containsAll(got, f.onlySolo) {
		t.Fatalf("alpha 索引标签集 = %v, want 含 %s", got, f.onlySolo)
	}
	if got := f.facet(t, f.onlySolo); got != 1 {
		t.Fatalf("onlySolo facet after merge = %d, want 1（并组后仍是一组）", got)
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// TestGroupTagIndexInvariantUnderRandomWrites 是防漂移的核心不变量：
// 随机做 20 次「加/删标签 + 改组」后，索引必须与由 model_tags 现算的集合**相等**。
//
// 为什么随机：维护点有四处（PatchMetadata / AssignGroup / AssignMembers / 标签合并删除），
// 逐一手写用例只能覆盖想得到的顺序；随机序列会把"先并组再加标签再拆组"这类组合抖出来。
func TestGroupTagIndexInvariantUnderRandomWrites(t *testing.T) {
	f := newGroupTagsFixture(t)
	models := []domain.ModelID{"a-1.0", "a-1.1", "b-1.0", "solo"}
	tags := []domain.TagID{f.onlyA0, f.onlyB0, f.onlySolo, f.shared, f.fresh}
	groupKeys := []string{"", f.alphaKey, f.betaKey, "gamma"}

	rng := rand.New(rand.NewSource(20261121))
	for i := 0; i < 20; i++ {
		modelID := models[rng.Intn(len(models))]
		switch rng.Intn(3) {
		case 0:
			tag := tags[rng.Intn(len(tags))]
			f.addTags(t, modelID, tag)
		case 1:
			tag := tags[rng.Intn(len(tags))]
			f.removeTags(t, modelID, tag)
		case 2:
			key := groupKeys[rng.Intn(len(groupKeys))]
			if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
				return tx.Models().AssignGroup(ctx, modelID, key, key, "1.0", 1_000_000, testNow)
			}); err != nil {
				t.Fatalf("step %d: AssignGroup(%s, %q): %v", i, modelID, key, err)
			}
		}
		// 每一步都核对：漂移一旦发生就能定位到具体操作。
		if got, want := groupTagPairs(t, f.db.sql), derivedGroupTagPairs(t, f.db.sql); !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d 之后索引漂移：\n got  = %v\n want = %v", i, got, want)
		}
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// containsAll 报告 sorted 里是否包含 want 的全部元素（两者都是标签 ID）。
func containsAll(have []string, want ...domain.TagID) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, w := range want {
		if !set[string(w)] {
			return false
		}
	}
	return true
}

// TestGroupTagIndexFollowsTagMergeAndDelete 钉住标签合并/删除这条写路径：
// 两者都直接改 model_tags（合并搬关联、删除由外键级联），索引是它的派生数据，
// 必须跟着走——否则分面会留下指向已删除标签的徽标（读路径 JOIN tags 会把行过滤掉，
// 但索引已经脏了，且不会自我修正）。
func TestGroupTagIndexFollowsTagMergeAndDelete(t *testing.T) {
	f := newGroupTagsFixture(t)

	// onlyA0 只挂在 alpha 的 a-1.0 上：合并进 fresh ⇒ alpha 的标签集里 onlyA0 换成 fresh。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Merge(ctx, f.onlyA0, f.fresh)
	}); err != nil {
		t.Fatalf("Tags().Merge: %v", err)
	}
	if got := f.facet(t, f.fresh); got != 1 {
		t.Fatalf("fresh facet after merge = %d, want 1（onlyA0 的关联被搬到 fresh）", got)
	}
	if got := f.facet(t, f.onlyA0); got != 0 {
		t.Fatalf("onlyA0 facet after merge = %d, want 0（标签已并入 fresh）", got)
	}
	assertGroupTagIndexMatches(t, f.db.sql)

	// 删除 fresh（无策略、被 alpha 引用 ⇒ 允许删除）：索引里它的行必须一并消失。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Delete(ctx, f.fresh)
	}); err != nil {
		t.Fatalf("Tags().Delete: %v", err)
	}
	if got := f.facet(t, f.fresh); got != 0 {
		t.Fatalf("fresh facet after delete = %d, want 0", got)
	}
	assertGroupTagIndexMatches(t, f.db.sql)
}

// TestGroupTagIndexSkipsInvisibleVersions 钉住索引路径的**正确性守卫**：
// 组内存在对当前主体不可见的版本时，不能只用组标签索引——否则不可见版本上的标签会
// 进徽标（违反"不可见 = 不存在"的 ACL 口径，且泄露"有个隐藏版本带这个标签"）。
// 此时必须退回精确路径（未收敛可见集 ⋈ model_tags）。
//
// 为什么索引本身不解决：model_group_tags 是可见性无关的组级格式（组标签 = 组内所有
// 版本标签的并集），它没有"版本对这个主体可不可见"的信息；同一行索引对特权主体应当
// 计数、对普通主体不应当。所以正确性只能由读路径的守卫给：组内有不可见成员 ⇒ 走精确路径。
func TestGroupTagIndexSkipsInvisibleVersions(t *testing.T) {
	f := newGroupTagsFixture(t)
	secret := domain.TagID("tag_secret")

	// 只允许 grp_x 的受限标签，挂在 alpha 的**非代表**版本 a-1.0 上：
	// 对无组主体而言 alpha 组仍可见（a-1.1），但 a-1.0 整体不可见。
	expected := f.rowVersion(t, "a-1.0")
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "grp_x", Name: "x", CreatedAt: testNow}); err != nil {
			return err
		}
		if err := tx.Tags().Create(ctx, domain.Tag{
			ID: secret, Type: domain.TagCustom, Name: "Secret", Canonical: "secret",
		}); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, secret, []domain.GroupID{"grp_x"}, testNow); err != nil {
			return err
		}
		_, err := tx.Models().PatchMetadata(ctx, "a-1.0", expected,
			domain.MetadataPatch{AddTags: []domain.TagID{secret}}, testNow)
		return err
	}); err != nil {
		t.Fatalf("seed restricted version: %v", err)
	}

	// 索引（可见性无关）里有这一行：alpha 组确实持有 secret。
	if got := groupTagSet(t, f.db.sql, f.alphaIdx); !containsAll(got, secret) {
		t.Fatalf("alpha 索引标签集 = %v, want 含 %s（索引是组级并集，与可见性无关）", got, secret)
	}

	facetAs := func(vis domain.VisibilityFilter, tagID domain.TagID) int {
		t.Helper()
		var res *domain.SearchResult
		if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			var err error
			res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
			return err
		}); err != nil {
			t.Fatalf("SearchVisible: %v", err)
		}
		return facetCount(res.Facets.Custom, tagID)
	}
	suggestAs := func(vis domain.VisibilityFilter, prefix string) []domain.TagSuggestion {
		t.Helper()
		var out []domain.TagSuggestion
		if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			var err error
			out, err = tx.Models().SuggestVisible(ctx, vis, prefix, nil, 10)
			return err
		}); err != nil {
			t.Fatalf("SuggestVisible: %v", err)
		}
		return out
	}

	// 普通主体（不在 grp_x）：不可见版本上的标签既不进分面，也不出现在联想里。
	if got := facetAs(f.vis(), secret); got != 0 {
		t.Fatalf("secret facet for unprivileged viewer = %d, want 0（不可见版本不进计数）", got)
	}
	if sugs := suggestAs(f.vis(), "sec"); len(sugs) != 0 {
		t.Fatalf("secret suggestions for unprivileged viewer = %+v, want none（与分面同口径）", sugs)
	}
	// 分面与筛选后的组数仍恒等：精确路径保证"徽标 == 点下去能筛出的组数"。
	var filtered *domain.SearchResult
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		filtered, err = tx.Models().SearchVisible(ctx, f.vis(), domain.SearchSpec{
			Filters: domain.Filters{Custom: []domain.TagID{secret}}, Limit: 10,
		})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible(filtered): %v", err)
	}
	if filtered.TotalEstimate != 0 {
		t.Fatalf("filtered total = %d, want 0（不可见版本筛不出来）", filtered.TotalEstimate)
	}

	// 特权主体（grp_x）：a-1.0 可见 ⇒ 分面 1、联想 1（两边同口径）。
	privileged := f.vis()
	privileged.GroupIDs = []domain.GroupID{"grp_x"}
	if got := facetAs(privileged, secret); got != 1 {
		t.Fatalf("secret facet for privileged viewer = %d, want 1", got)
	}
	if sugs := suggestAs(privileged, "sec"); len(sugs) != 1 || sugs[0].Count != 1 {
		t.Fatalf("secret suggestions for privileged viewer = %+v, want exactly 1 with count 1", sugs)
	}
}
