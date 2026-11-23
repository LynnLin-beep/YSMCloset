package sqlite

// 本文件覆盖设计稿 §13 的**单遍重建**在 SQLite 适配器这一侧的两个契约：
//
//  1. TagsForModels 的**口径**必须与 FacetsVisible 严丝合缝：拿 ListRepresentativeIDs
//     的 id 去批量取标签、在应用层聚合（app.FacetsFromTags），结果必须与真实的分面 SQL
//     **逐字段相等**（含每类型顺序、截断、空类型形状）。这是 §13.4 的核心验收——
//     单遍把分面从一条 SQL 挪到了 Go 里，口径一分叉就只剩"徽标数字有点怪"。
//  2. TagsForModels 的**形状**：按 model_id 索引的批量 IN、分批（SQLite 绑定参数上限
//     32766，50k 逐版本库一条 IN 会直接报错）、不扫可见集。

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// facetsViaOnePass 在**同一个事务**里跑两条路径，返回它们的产物：
//
//	got  —— ListRepresentativeIDs → TagsForModels → app.FacetsFromTags（单遍）
//	want —— FacetsVisible（"FacetsVisible + 快照"那条 SQL 口径）
//
// 同一事务的意义：数据不可能在两者之间变化，差异只可能来自实现口径。
func facetsViaOnePass(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec) (got, want domain.Facets, ids []domain.ModelID) {
	t.Helper()
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		ids, _, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
		if err != nil {
			return err
		}
		tags, err := tx.Models().TagsForModels(ctx, ids)
		if err != nil {
			return err
		}
		got = app.FacetsFromTags(ids, tags)
		want, err = tx.Models().FacetsVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("单遍分面: %v", err)
	}
	return got, want, ids
}

// TestFacetsFromTagsMatchesFacetsVisible 是 §13.4 的等价性用例（适配器层）：
// 同一数据集、同一 spec，单遍聚合与分面 SQL 的 Facets 必须逐字段相等。
//
// 数据集是 suggestGroupFixture（组 A 三版本、组 B 两版本、未分组 solo），它覆盖了
// §4.6 的关键形态：**只挂在非代表版本上的标签（oldonly）在分面里是 0**。
// 另外三行分别覆盖：逐版本口径（一行一个版本 ⇒ oldonly 也要数）、关键词、ACL（把
// 代表版本 a-1.10 挡掉后代表退回 a-1.9，oldonly 重新出现在分面里）、空结果。
func TestFacetsFromTagsMatchesFacetsVisible(t *testing.T) {
	t.Run("默认收敛", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		got, want, ids := facetsViaOnePass(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})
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
		got, want, ids := facetsViaOnePass(t, f.db, f.vis(), spec)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if len(ids) != 6 {
			t.Fatalf("逐版本 id = %v, want 6 条", ids)
		}
		// 逐版本口径：一行一个版本，非代表版本的标签也要数（oldonly 2、multi 6）。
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
		got, want, ids := facetsViaOnePass(t, f.db, f.vis(), spec)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		if len(ids) != 1 || ids[0] != "solo" {
			t.Fatalf("关键词 solo 的代表 = %v, want [solo]", ids)
		}
		// 关键词会缩小分面的输入集合（与 SQL 的 visibleSetSQL 同义）。
		if c := facetCount(got.Custom, f.multi); c != 1 {
			t.Fatalf("multi = %d, want 1（只有 solo 命中关键词）: %+v", c, got.Custom)
		}
	})

	t.Run("ACL 挡掉代表版本", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		addRestrictedTagTo(t, f.db, "a-1.10", "tag-restricted-a", "group-other")
		got, want, ids := facetsViaOnePass(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		for _, id := range ids {
			if id == "a-1.10" {
				t.Fatalf("不可见的 a-1.10 仍出现在代表集里: %v", ids)
			}
		}
		// 代表退回 a-1.9（带 oldonly）⇒ oldonly 重新出现在分面里，且计数是代表版本口径。
		if c := facetCount(got.Custom, f.oldOnly); c != 1 {
			t.Fatalf("oldonly = %d, want 1（a-1.9 成了代表版本）: %+v", c, got.Custom)
		}
		if c := facetCount(got.Custom, "tag-restricted-a"); c != 0 {
			t.Fatalf("受限标签 = %d, want 0（它挂在不被授权的版本上）: %+v", c, got.Custom)
		}
	})

	t.Run("空结果", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		got, want, ids := facetsViaOnePass(t, f.db, f.vis(),
			domain.SearchSpec{PrefixTerms: []string{"nosuchterm"}, Limit: 10})
		if len(ids) != 0 {
			t.Fatalf("空结果的代表集 = %v, want 空", ids)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("单遍分面 = %+v\nwant（FacetsVisible） %+v", got, want)
		}
		// 空类型必须是空切片（不是 nil）：两个后端、两条路径在 JSON 上都给 []。
		if got.Author == nil || got.Custom == nil {
			t.Fatalf("空结果的类型切片是 nil，want 空切片: %+v", got)
		}
	})
}

// TestFacetsFromTagsTruncatesPerType 钉住「每类型最多 domain.FacetLimit 条」这条口径：
// 205 个同类型标签全部挂在同一个模型上（计数全为 1、name 互不相同），两条路径都必须
// 只返回按 name 升序的前 200 条。
//
// 为什么值得单独一条：截断只在"标签比上限多"的库上发生（自定义标签最容易长到几百），
// 而它恰恰是"排序 + 截断"两段逻辑里最容易只写一半的地方（排序了没截断、或截断后顺序变了）。
func TestFacetsFromTagsTruncatesPerType(t *testing.T) {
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

	got, want, _ := facetsViaOnePass(t, db, vis, domain.SearchSpec{Limit: 10})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("单遍分面与 FacetsVisible 不等（含顺序与截断）:\n 单遍 custom = %d 条\n SQL   custom = %d 条", len(got.Custom), len(want.Custom))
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

// TestTagsForModelsBatchesLargeIDSets 钉住分批：50k 逐版本库一条 IN 会撞上 SQLite 的
// 绑定参数上限（32766），所以实现必须按 tagsForModelsBatch 分批；这里 2500 个 id
// 应当恰好变成 3 条 IN 查询（2 批满 + 1 批余数），且每条都是按 model_id 索引的
// 批量取关联（不扫可见集），每条的 id 数量都不超过 tagsForModelsBatch。
func TestTagsForModelsBatchesLargeIDSets(t *testing.T) {
	f := newSuggestGroupFixture(t)
	// 用 2 批多一点：恰好证明"分批之后每条 SQL 都还在参数上限之内"，而不是只发一条。
	n := 2*tagsForModelsBatch + 7
	ids := make([]domain.ModelID, n)
	for i := range ids {
		ids[i] = domain.ModelID(fmt.Sprintf("ghost-%04d", i))
	}

	rec := &recordingQuerier{}
	var got map[domain.ModelID][]domain.Tag
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = sqltx.q
		var err error
		got, err = (&modelRepo{q: rec}).TagsForModels(ctx, ids)
		return err
	}); err != nil {
		t.Fatalf("TagsForModels: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("不存在的 id 不该有标签, 实得 %d 条", len(got))
	}
	if want := (n + tagsForModelsBatch - 1) / tagsForModelsBatch; len(rec.queries) != want {
		t.Fatalf("SQL 条数 = %d, want %d（每批 %d 个 id）", len(rec.queries), want, tagsForModelsBatch)
	}
	for _, q := range rec.queries {
		if !strings.Contains(q, `mt.model_id IN (`) {
			t.Fatalf("批量取标签的 SQL 形状不对（缺按 model_id 的 IN）:\n%s", q)
		}
		for _, forbidden := range []string{`FROM models`, `GROUP BY`, `ORDER BY m.`} {
			if strings.Contains(q, forbidden) {
				t.Fatalf("批量取标签的 SQL 含 %q（它只该按索引取关联，不扫可见集）:\n%s", forbidden, q)
			}
		}
	}
}

// TestTagsForModelsEmptyIDsIssuesNoQuery 钉住"空 ids 不发查询"：
// 空结果快照的重建因此连一条 SQL 都不付（§13 对空结果的收益）。
func TestTagsForModelsEmptyIDsIssuesNoQuery(t *testing.T) {
	f := newSuggestGroupFixture(t)
	rec := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = sqltx.q
		got, err := (&modelRepo{q: rec}).TagsForModels(ctx, nil)
		if err != nil {
			return err
		}
		if len(got) != 0 {
			t.Fatalf("空 ids 返回了 %d 条标签", len(got))
		}
		return nil
	}); err != nil {
		t.Fatalf("TagsForModels: %v", err)
	}
	if len(rec.queries) != 0 {
		t.Fatalf("空 ids 发了 %d 条查询, want 0:\n%s", len(rec.queries), strings.Join(rec.queries, "\n"))
	}
}
