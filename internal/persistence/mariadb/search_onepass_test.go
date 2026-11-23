package mariadb

// 本文件覆盖设计稿 §13 的**单遍重建**在 MariaDB 适配器这一侧的两件事：
//
//  1. **口径**：FacetCountsForModels 的分批聚合结果（合并后）必须与 FacetsVisible
//     逐字段相等（含每类型顺序、截断、空类型形状）。这是 §13.4 的核心验收。
//  2. **形状**：一次调用只发一条按 model_id 索引的 `IN (...)` + `GROUP BY`，不扫可见集、
//     不带 ORDER BY/LIMIT（排序与截断在合并之后做，先截断会让跨批计数变少）。
//
// 内存断言放在 SQLite 侧（`TestFacetCountsForModelsDoesNotCopyTagRows`）：那份数据集用
// 原始 SQL 灌 8000 行，跑在任何机器上都很快；本文件只做口径/形状对照。

import (
	"context"
	"fmt"
	"reflect"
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
		if c := facetCount(got.Custom, f.multi); c != 3 {
			t.Fatalf("multi = %d, want 3（a-1.10 + b-2.0 + solo）: %+v", c, got.Custom)
		}
		if c := facetCount(got.Custom, f.oldOnly); c != 0 {
			t.Fatalf("oldonly = %d, want 0（只挂在非代表版本上，§4.6）: %+v", c, got.Custom)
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
func TestMergeFacetCountsTruncatesPerType(t *testing.T) {
	const extra = domain.FacetLimit + 5
	db := openTestDB(t)
	vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}
	tagIDs := make([]domain.TagID, 0, extra)
	for i := 0; i < extra; i++ {
		tagIDs = append(tagIDs, domain.TagID(fmt.Sprintf("tag-extra-%03d", i)))
	}
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for i, id := range tagIDs {
			if err := tx.Tags().Create(ctx, domain.Tag{
				ID: id, Type: domain.TagCustom,
				Name: fmt.Sprintf("Extra %03d", i), Canonical: fmt.Sprintf("extra %03d", i),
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
			ID: "limit-model", SourceID: src.ID, DisplayName: "Limit Model", SearchKey: normalizeKey("Limit Model"),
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
	if got.Custom[0].Name != "Extra 000" {
		t.Fatalf("首条 = %q, want %q（count 相同按 name 升序）", got.Custom[0].Name, "Extra 000")
	}
	if last := got.Custom[len(got.Custom)-1].Name; last != fmt.Sprintf("Extra %03d", domain.FacetLimit-1) {
		t.Fatalf("末条 = %q, want %q（截断取前 200 条）", last, fmt.Sprintf("Extra %03d", domain.FacetLimit-1))
	}
}

// TestFacetCountsForModelsShape 用 SQL 形状钉住三件事：
//
//   - 一次调用**只发一条**查询（批的切分在调用方）；
//   - 形状是"按 model_id 索引的 IN + JOIN tags + GROUP BY"，不扫可见集（没有 FROM models）、
//     **不带 ORDER BY / LIMIT**（排序与截断在合并之后做）；
//   - 空 ids 一条都不发。
func TestFacetCountsForModelsShape(t *testing.T) {
	f := newSuggestGroupFixture(t)

	ids := make([]domain.ModelID, 1500)
	for i := range ids {
		ids[i] = domain.ModelID(fmt.Sprintf("ghost-%04d", i))
	}
	rec := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = mtx.q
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

	rec2 := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec2.querier = mtx.q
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
