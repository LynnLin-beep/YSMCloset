package sqlite

// 本文件覆盖设计稿 §13 的**单遍重建**在 SQLite 适配器这一侧的三件事：
//
//  1. **口径**：FacetCountsForModels 的分批聚合结果（合并后）必须与 FacetsVisible
//     逐字段相等（含每类型顺序、截断、空类型形状）。这是 §13.4 的核心验收。
//  2. **形状**：一次调用只发一条按 model_id 索引的 `IN (...)` + `GROUP BY`，不扫可见集、
//     不带 ORDER BY/LIMIT（排序与截断在合并之后做，先截断会让跨批计数变少）。
//  3. **内存**（Fix round 1）：单遍重建不再把标签行搬进 Go——用 runtime.ReadMemStats
//     断言"分批聚合 + 合并"的总分配 < 8 MB，并用同一数据上的"搬行"版本作对照，
//     证明这条断言真的能区分两种实现。

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// facetCountsViaOnePass 在**同一个事务**里跑两条路径，返回它们的产物：
//
//	got  —— ListRepresentativeIDs → 分批 FacetCountsForModels → app.MergeFacetCounts
//	want —— FacetsVisible（"FacetsVisible + 快照"那条 SQL 口径）
//
// 同一事务的意义：数据不可能在两者之间变化，差异只可能来自实现口径。
func facetCountsViaOnePass(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec) (got, want domain.Facets, ids []domain.ModelID) {
	t.Helper()
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		ids, _, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
		if err != nil {
			return err
		}
		batches, err := facetCountBatches(ctx, tx, ids)
		if err != nil {
			return err
		}
		got = app.MergeFacetCounts(batches)
		want, err = tx.Models().FacetsVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("单遍分面: %v", err)
	}
	return got, want, ids
}

// facetCountBatches 复刻应用层的分批口径（app.facetsFor 的循环）：
// 按 app.FacetCountBatch 切分代表 id，逐批调用 FacetCountsForModels。
//
// 为什么用例要复刻这一段而不是调 app 的私有函数：适配器层没有 App 实例（会成环），
// 而"批大小"是 app 导出的常量——用例与实现共用同一个值，就不会出现"用例按 1000 切、
// 实现按别的切"这种没被测过的组合。
func facetCountBatches(ctx context.Context, tx app.Tx, ids []domain.ModelID) ([][]domain.FacetCount, error) {
	batches := make([][]domain.FacetCount, 0, (len(ids)+app.FacetCountBatch-1)/app.FacetCountBatch)
	for start := 0; start < len(ids); start += app.FacetCountBatch {
		end := start + app.FacetCountBatch
		if end > len(ids) {
			end = len(ids)
		}
		part, err := tx.Models().FacetCountsForModels(ctx, ids[start:end])
		if err != nil {
			return nil, err
		}
		batches = append(batches, part)
	}
	return batches, nil
}

// TestFacetCountsMatchFacetsVisible 是 §13.4 的等价性用例（适配器层）：
// 同一数据集、同一 spec，分批聚合（合并后）与分面 SQL 的 Facets 必须逐字段相等。
//
// 数据集是 suggestGroupFixture（组 A 三版本、组 B 两版本、未分组 solo），它覆盖了
// §4.6 的关键形态：**只挂在非代表版本上的标签（oldonly）在分面里是 0**。
// 其余四行分别覆盖：逐版本口径、关键词、ACL（把代表版本 a-1.10 挡掉后代表退回 a-1.9，
// oldonly 重新出现在分面里）、空结果。
func TestFacetCountsMatchFacetsVisible(t *testing.T) {
	t.Run("默认收敛", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		got, want, ids := facetCountsViaOnePass(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if len(ids) != 3 {
			t.Fatalf("代表版本 = %v, want 3 个（两组 + solo）", ids)
		}
		// 代表版本口径的硬编码期望（不依赖另一条路径）：multi 在 3 个代表上、oldonly 只在
		// 非代表版本上 ⇒ 0。
		if c := facetCount(got.Custom, f.multi); c != 3 {
			t.Fatalf("multi = %d, want 3（a-1.10 + b-2.0 + solo）: %+v", c, got.Custom)
		}
		if c := facetCount(got.Custom, f.oldOnly); c != 0 {
			t.Fatalf("oldonly = %d, want 0（只挂在非代表版本上，§4.6）: %+v", c, got.Custom)
		}
		if c := facetCount(got.Custom, f.miku); c != 1 {
			t.Fatalf("miku = %d, want 1（solo）: %+v", c, got.Custom)
		}
	})

	t.Run("逐版本", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		spec := domain.SearchSpec{Limit: 10, Ungrouped: true}
		got, want, ids := facetCountsViaOnePass(t, f.db, f.vis(), spec)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if len(ids) != 6 {
			t.Fatalf("逐版本 id = %v, want 6 条", ids)
		}
		if c := facetCount(got.Custom, f.oldOnly); c != 2 {
			t.Fatalf("oldonly = %d, want 2（逐版本时数全部可见版本）", c)
		}
		if c := facetCount(got.Custom, f.multi); c != 6 {
			t.Fatalf("multi = %d, want 6（逐版本时数全部可见版本）", c)
		}
	})

	t.Run("关键词", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		spec := domain.SearchSpec{PrefixTerms: []string{"solo"}, Limit: 10}
		got, want, ids := facetCountsViaOnePass(t, f.db, f.vis(), spec)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if len(ids) != 1 || ids[0] != "solo" {
			t.Fatalf("关键词 solo 的代表 = %v, want [solo]", ids)
		}
		if c := facetCount(got.Custom, f.multi); c != 1 {
			t.Fatalf("multi = %d, want 1（只有 solo 命中关键词）: %+v", c, got.Custom)
		}
	})

	t.Run("ACL 挡掉代表版本", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		addRestrictedTagTo(t, f.db, "a-1.10", "tag-restricted-a", "group-other")
		got, want, ids := facetCountsViaOnePass(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		for _, id := range ids {
			if id == "a-1.10" {
				t.Fatalf("不可见的 a-1.10 仍出现在代表集里: %v", ids)
			}
		}
		if c := facetCount(got.Custom, f.oldOnly); c != 1 {
			t.Fatalf("oldonly = %d, want 1（a-1.9 成了代表版本）: %+v", c, got.Custom)
		}
		if c := facetCount(got.Custom, "tag-restricted-a"); c != 0 {
			t.Fatalf("受限标签 = %d, want 0（它挂在不被授权的版本上）: %+v", c, got.Custom)
		}
	})

	t.Run("空结果", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		got, want, ids := facetCountsViaOnePass(t, f.db, f.vis(),
			domain.SearchSpec{PrefixTerms: []string{"nosuchterm"}, Limit: 10})
		if len(ids) != 0 {
			t.Fatalf("空结果的代表集 = %v, want 空", ids)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if got.Author == nil || got.Custom == nil {
			t.Fatalf("空结果的类型切片是 nil，want 空切片: %+v", got)
		}
	})
}

// TestMergeFacetCountsTruncatesPerType 钉住「每类型最多 domain.FacetLimit 条」这条口径：
// 205 个同类型标签全部挂在同一个模型上（计数全为 1、name 互不相同），单批计数交给
// MergeFacetCounts 后必须只返回按 name 升序的前 200 条，且与 FacetsVisible 逐字段相等。
//
// 为什么值得单独一条：截断只在"标签比上限多"的库上发生，而它恰恰是"排序 + 截断"两段
// 逻辑里最容易只写一半的地方（排序了没截断、或截断后顺序变了）。另外它同时证明**SQL 侧
// 不截断**：FacetCountsForModels 返回 205 条，截断发生在合并之后（否则两条路径条数一致
// 但"哪 200 条"会因批内先截断而不同）。
func TestMergeFacetCountsTruncatesPerType(t *testing.T) {
	const extra = domain.FacetLimit + 5
	db := openTestDB(t)
	vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}
	tagIDs := make([]domain.TagID, 0, extra)
	for i := 0; i < extra; i++ {
		// 名字带零填充，保证按 name 升序就是按序号升序（字符串比较）。
		tagIDs = append(tagIDs, domain.TagID(fmt.Sprintf("tag-extra-%03d", i)))
	}
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for i, id := range tagIDs {
			if err := tx.Tags().Create(ctx, domain.Tag{
				ID: id, Type: domain.TagCustom, Name: fmt.Sprintf("Extra %03d", i), Canonical: fmt.Sprintf("extra %03d", i),
			}); err != nil {
				return err
			}
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		src, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src-limit", RootID: "root", RelPath: "limit",
			FileKind: domain.FileDir, Status: domain.SourceActive,
			CreatedAt: testNow, UpdatedAt: testNow,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: "limit-model", SourceID: src.ID, DisplayName: "Limit Model", SearchKey: "limit model",
			State: domain.ModelPublished, CreatedAt: testNow, UpdatedAt: testNow,
		}); err != nil {
			return err
		}
		_, err = tx.Models().PatchMetadata(ctx, "limit-model", 1, domain.MetadataPatch{AddTags: tagIDs}, testNow)
		return err
	})
	if err != nil {
		t.Fatalf("truncation fixture: %v", err)
	}

	got, want, _ := facetCountsViaOnePass(t, db, vis, domain.SearchSpec{Limit: 10})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("单遍分面与 FacetsVisible 不等（含顺序与截断）:\n 单遍 custom = %d 条\n SQL   custom = %d 条",
			len(got.Custom), len(want.Custom))
	}
	if len(got.Custom) != domain.FacetLimit {
		t.Fatalf("custom 分面 = %d 条, want %d（每类型截断）", len(got.Custom), domain.FacetLimit)
	}
	// 计数全是 1 ⇒ 按 name 升序；"Extra 000".."Extra 199" 是前 200 条。
	if got.Custom[0].Name != "Extra 000" {
		t.Fatalf("首条 = %q, want %q（count 相同按 name 升序）", got.Custom[0].Name, "Extra 000")
	}
	if last := got.Custom[len(got.Custom)-1].Name; last != fmt.Sprintf("Extra %03d", domain.FacetLimit-1) {
		t.Fatalf("末条 = %q, want %q（截断取前 200 条）", last, fmt.Sprintf("Extra %03d", domain.FacetLimit-1))
	}
}

// TestFacetCountsForModelsShape 用 SQL 形状钉住三件事：
//
//   - 一次调用**只发一条**查询（批的切分在调用方，适配器不偷偷再分/再合）；
//   - 形状是"按 model_id 索引的 IN + JOIN tags + GROUP BY"，不扫可见集（没有 FROM models）、
//     **不带 ORDER BY / LIMIT**（排序与截断在合并之后做）；
//   - 空 ids 一条都不发。
func TestFacetCountsForModelsShape(t *testing.T) {
	f := newSuggestGroupFixture(t)

	// 1500 个 id：即使全部不存在也不该报错（SQLite 绑定参数上限 32766），且仍是一条查询。
	ids := make([]domain.ModelID, 1500)
	for i := range ids {
		ids[i] = domain.ModelID(fmt.Sprintf("ghost-%04d", i))
	}
	rec := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = sqltx.q
		out, err := (&modelRepo{q: rec}).FacetCountsForModels(ctx, ids)
		if err != nil {
			return err
		}
		if len(out) != 0 {
			t.Fatalf("不存在的 id 不该有计数, 实得 %d 条", len(out))
		}
		return nil
	}); err != nil {
		t.Fatalf("FacetCountsForModels: %v", err)
	}
	if len(rec.queries) != 1 {
		t.Fatalf("SQL 条数 = %d, want 1（适配器只发这一批的一条）", len(rec.queries))
	}
	q := rec.queries[0]
	if !strings.Contains(q, `mt.model_id IN (`) {
		t.Fatalf("SQL 形状不对（缺按 model_id 的 IN）:\n%s", q)
	}
	if !strings.Contains(q, `GROUP BY mt.tag_id`) {
		t.Fatalf("SQL 形状不对（缺按标签的 GROUP BY——聚合必须在库里做）:\n%s", q)
	}
	for _, forbidden := range []string{`FROM models`, `ORDER BY`, `LIMIT`} {
		if strings.Contains(q, forbidden) {
			t.Fatalf("SQL 含 %q（不该扫可见集 / 不该排序 / 不该截断）:\n%s", forbidden, q)
		}
	}

	// 空 ids：一条都不发。
	rec2 := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec2.querier = sqltx.q
		out, err := (&modelRepo{q: rec2}).FacetCountsForModels(ctx, nil)
		if err != nil {
			return err
		}
		if len(out) != 0 {
			t.Fatalf("空 ids 返回了 %d 条计数", len(out))
		}
		return nil
	}); err != nil {
		t.Fatalf("FacetCountsForModels(nil): %v", err)
	}
	if len(rec2.queries) != 0 {
		t.Fatalf("空 ids 发了 %d 条查询, want 0:\n%s", len(rec2.queries), strings.Join(rec2.queries, "\n"))
	}
}

// seedBulkModels 用**原始 SQL** 批量灌 n 个未分组模型（每个挂 4 个标签），
// 供内存与分批用例使用：走仓储逐条写入要几秒，而这里只需要证明"分配量"。
//
// 直接写表而不是走仓储的理由：Create/PatchMetadata 会逐条 bump catalog_epoch、逐条
// 走事务；本用例关心的是**读路径**的分配，写路径的成本只会拖慢用例。
func seedBulkModels(t *testing.T, db *DB, n int) {
	t.Helper()
	const batch = 500 // 500 × 6 列 = 3000 个参数，远低于 SQLite 的 32766
	tagIDs := []string{"tag-bulk-a", "tag-bulk-b", "tag-bulk-c", "tag-bulk-d"}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, id := range tagIDs {
			if err := tx.Tags().Create(ctx, domain.Tag{
				ID: domain.TagID(id), Type: domain.TagCustom, Name: id, Canonical: id,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed tags: %v", err)
	}
	micro := testNow.UnixMicro()
	for start := 0; start < n; start += batch {
		end := start + batch
		if end > n {
			end = n
		}
		var (
			srcVals  []string
			srcArgs  []any
			mdlVals  []string
			mdlArgs  []any
			mtVals   []string
			mtArgs   []any
		)
		for i := start; i < end; i++ {
			id := fmt.Sprintf("bulk-%07d", i)
			srcVals = append(srcVals, "(?, ?, ?, ?, ?, ?, ?)")
			srcArgs = append(srcArgs, "src-"+id, "root", id, string(domain.FileDir),
				string(domain.SourceActive), micro-int64(i), micro-int64(i))
			mdlVals = append(mdlVals, "(?, ?, ?, ?, ?, ?, ?)")
			mdlArgs = append(mdlArgs, id, "src-"+id, id, id,
				string(domain.ModelPublished), micro-int64(i), micro-int64(i))
			for _, tag := range tagIDs {
				mtVals = append(mtVals, "(?, ?)")
				mtArgs = append(mtArgs, id, tag)
			}
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at) VALUES `+
				strings.Join(srcVals, ","), srcArgs...); err != nil {
			t.Fatalf("seed sources: %v", err)
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at) VALUES `+
				strings.Join(mdlVals, ","), mdlArgs...); err != nil {
			t.Fatalf("seed models: %v", err)
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO model_tags (model_id, tag_id) VALUES `+strings.Join(mtVals, ","), mtArgs...); err != nil {
			t.Fatalf("seed model_tags: %v", err)
		}
	}
}

// TestFacetCountsForModelsDoesNotCopyTagRows 是 Fix round 1 的**内存断言**：
//
// 单遍重建的"取分面"这一步（按批聚合 + Go 合并）总分配必须 < 8 MB。
// 同一份数据上用"把标签行搬进 Go"的旧形状作对照，断言它明显更贵（> 2 倍）——
// 否则这条阈值可能只是"数据集太小"而不是"实现真的没搬行"。
//
// 为什么用 TotalAlloc：它是累计分配字节（GC 不影响），正好对应"这次重建造了多少垃圾"。
// 为什么上限取 8 MB：8000 个代表 × 4 标签 = 32000 行；旧形状在 20k/10k 组基准库上
// 实测约 565 B/行（≈18 MB），新形状只回 4 条计数（每次重建 < 1 MB）。
func TestFacetCountsForModelsDoesNotCopyTagRows(t *testing.T) {
	const n = 8000
	db := openTestDB(t)
	seedBulkModels(t, db, n)
	vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}

	var ids []domain.ModelID
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		ids, _, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs: %v", err)
	}
	if len(ids) != n {
		t.Fatalf("代表版本 = %d, want %d（数据集没灌对）", len(ids), n)
	}

	var sinkFacets domain.Facets
	onePass := measureAlloc(t, func() {
		var batches [][]domain.FacetCount
		if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			var err error
			batches, err = facetCountBatches(ctx, tx, ids)
			return err
		}); err != nil {
			t.Fatalf("分批聚合: %v", err)
		}
		sinkFacets = app.MergeFacetCounts(batches)
	})
	if c := facetCount(sinkFacets.Custom, "tag-bulk-a"); c != n {
		t.Fatalf("bulk-a = %d, want %d（结果不对说明测量段跑歪了）", c, n)
	}

	rowFetch := measureAlloc(t, func() {
		_ = fetchTagRows(t, db, ids)
	})

	t.Logf("取分面分配：分批聚合 %d B / 搬行 %d B（%d 个代表，%d 行关联）",
		onePass, rowFetch, len(ids), len(ids)*4)
	const limit = 8 << 20
	if onePass > limit {
		t.Fatalf("分批聚合分配 = %.1f MB, want < %.1f MB（分面不该把标签行搬进 Go）",
			float64(onePass)/(1<<20), float64(limit)/(1<<20))
	}
	if rowFetch < 2*onePass {
		t.Fatalf("对照的搬行版本只分配了 %d B（新实现 %d B）：数据集太小或对照失效，阈值失去意义",
			rowFetch, onePass)
	}
}

// fetchTagRows 是 Fix round 1 之前的形状（把每个代表的标签行取回 Go）：
// 它只用于内存对照，**不是**生产路径。
func fetchTagRows(t *testing.T, db *DB, ids []domain.ModelID) map[domain.ModelID][]domain.Tag {
	t.Helper()
	out := make(map[domain.ModelID][]domain.Tag, len(ids))
	for start := 0; start < len(ids); start += app.FacetCountBatch {
		end := start + app.FacetCountBatch
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = string(id)
		}
		rows, err := db.sql.QueryContext(context.Background(),
			`SELECT mt.model_id, t.id, t.type, t.name, t.canonical
			 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
			 WHERE mt.model_id IN (`+placeholders(len(batch))+`)`, args...)
		if err != nil {
			t.Fatalf("对照查询: %v", err)
		}
		for rows.Next() {
			var (
				modelID domain.ModelID
				tag     domain.Tag
			)
			if err := rows.Scan(&modelID, &tag.ID, &tag.Type, &tag.Name, &tag.Canonical); err != nil {
				rows.Close()
				t.Fatalf("对照扫描: %v", err)
			}
			out[modelID] = append(out[modelID], tag)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("对照迭代: %v", err)
		}
		rows.Close()
	}
	return out
}

// measureAlloc 返回 fn 期间累计分配的字节数（TotalAlloc 差值；GC 不影响）。
func measureAlloc(t *testing.T, fn func()) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}
