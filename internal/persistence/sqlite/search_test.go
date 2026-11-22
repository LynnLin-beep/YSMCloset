package sqlite

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// searchFixture 是检索/分面专用数据集。
//
//	author X: m1(Miku Hatsune, W1) m2(Mikoto Kitsune, W2) m6(mikan, W1) m5(hidden fox, W1, 受限)
//	author Y: m3(小狐丸, W1) m4(ミク, W2)
type searchFixture struct {
	db *DB

	authorX, authorY domain.TagID
	work1, work2     domain.TagID
	restricted       domain.TagID
	groupA           domain.GroupID

	m1, m2, m3, m4, m5, m6 domain.ModelID
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	f := &searchFixture{
		db:         openTestDB(t),
		authorX:    "tag-author-x",
		authorY:    "tag-author-y",
		work1:      "tag-work-1",
		work2:      "tag-work-2",
		restricted: "tag-restricted",
		groupA:     "group-a",
		m1:         "model-miku",
		m2:         "model-mikoto",
		m3:         "model-kitsune",
		m4:         "model-miku-jp",
		m5:         "model-hidden",
		m6:         "model-mikan",
	}
	ctx := context.Background()
	err := f.db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: f.groupA, Name: "a", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, tg := range []domain.Tag{
			{ID: f.authorX, Type: domain.TagAuthor, Name: "X", Canonical: "x"},
			{ID: f.authorY, Type: domain.TagAuthor, Name: "Y", Canonical: "y"},
			{ID: f.work1, Type: domain.TagWork, Name: "W1", Canonical: "w1"},
			{ID: f.work2, Type: domain.TagWork, Name: "W2", Canonical: "w2"},
			{ID: f.restricted, Type: domain.TagCustom, Name: "Restricted", Canonical: "restricted"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Policies().Set(ctx, f.restricted, []domain.GroupID{f.groupA}, testNow); err != nil {
			return err
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		specs := []struct {
			id    domain.ModelID
			name  string
			tags  []domain.TagID
			stamp int
		}{
			{f.m1, "Miku Hatsune", []domain.TagID{f.authorX, f.work1}, 0},
			{f.m2, "Mikoto Kitsune", []domain.TagID{f.authorX, f.work2}, 1},
			{f.m3, "小狐丸", []domain.TagID{f.authorY, f.work1}, 2},
			{f.m4, "ミク", []domain.TagID{f.authorY, f.work2}, 3},
			{f.m5, "hidden fox", []domain.TagID{f.authorX, f.work1, f.restricted}, 4},
			{f.m6, "mikan", []domain.TagID{f.authorX, f.work1}, 5},
		}
		for _, s := range specs {
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root", RelPath: string(s.id),
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: s.name, SearchKey: normalizeKey(s.name),
				State:     domain.ModelPublished,
				CreatedAt: testNow.Add(minutes(s.stamp)), UpdatedAt: testNow.Add(minutes(s.stamp)),
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			if len(s.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, s.id, 1, domain.MetadataPatch{AddTags: s.tags}, testNow.Add(minutes(s.stamp))); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("search fixture: %v", err)
	}
	return f
}

func (f *searchFixture) search(t *testing.T, vis domain.VisibilityFilter, spec domain.SearchSpec) *domain.SearchResult {
	t.Helper()
	var res *domain.SearchResult
	err := f.db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return res
}

func TestSearchVisibleFTS5Prefix(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	res := f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"mik"}, Limit: 10})
	ids := summaryIDs(res.Items)
	assertIDs(t, ids, f.m1, f.m2, f.m6)

	// 前缀必须锚定词首：内层子串不命中。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"atsune"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("infix term matched: %v", summaryIDs(res.Items))
	}
}

func TestSearchVisibleCJKLiteralSubstring(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"小狐"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m3)

	// 短词与日文同样走字面子串分支。
	res = f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"ミク"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m4)
}

func TestSearchVisibleCJKLiteralIsNotFTSSyntax(t *testing.T) {
	f := newSearchFixture(t)
	// 引号、星号、减号在字面分支里必须按普通字符处理：不报 FTS 语法错误，也不放宽匹配。
	for _, raw := range []string{`"mik`, `mik*`, `-mik`} {
		if res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{raw}, Limit: 10}); res == nil {
			t.Fatalf("nil result for %q", raw)
		}
	}
	// 字面分支不解释通配符：`%` 是普通字符而不是 LIKE 通配符。
	if res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"%"}, Limit: 10}); len(res.Items) != 0 {
		t.Fatalf("LIKE wildcard was not escaped: %v", summaryIDs(res.Items))
	}
	// 词元里的引号只影响 FTS 表达式转义，不能让 FTS 语法报错。
	if res := f.search(t, f.vis(), domain.SearchSpec{PrefixTerms: []string{`mik"`, `AND`, `hidden`}, Limit: 10}); res == nil {
		t.Fatal("nil result for quoted prefix term")
	}
}

func TestSearchVisibleFacetsIgnoreOwnFilterOnly(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis() // 无组：m5 不可见

	res := f.search(t, vis, domain.SearchSpec{
		Filters: domain.Filters{Author: []domain.TagID{f.authorX}},
		Limit:   10,
	})
	// 结果集受 author=X 限制。
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m6)

	// author 分面忽略自身筛选：X=3（m1/m2/m6），Y=2（m3/m4）。
	if got := facetCount(res.Facets.Author, f.authorX); got != 3 {
		t.Fatalf("author X facet = %d, want 3 (facet must ignore its own filter)", got)
	}
	if got := facetCount(res.Facets.Author, f.authorY); got != 2 {
		t.Fatalf("author Y facet = %d, want 2", got)
	}
	// work 分面必须保留 author=X 筛选：W1=2（m1,m6），W2=1（m2）。
	if got := facetCount(res.Facets.Work, f.work1); got != 2 {
		t.Fatalf("work W1 facet = %d, want 2", got)
	}
	if got := facetCount(res.Facets.Work, f.work2); got != 1 {
		t.Fatalf("work W2 facet = %d, want 1", got)
	}
	if res.TotalEstimate != 3 {
		t.Fatalf("total = %d, want 3", res.TotalEstimate)
	}
}

func TestSearchVisibleFacetsOnlyCountVisibleSet(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})

	// m5 带 author X 但对无组用户不可见，计数不得包含它。
	if got := facetCount(res.Facets.Author, f.authorX); got != 3 {
		t.Fatalf("author X facet = %d, want 3 (hidden model must not be counted)", got)
	}
	if got := facetCount(res.Facets.Custom, f.restricted); got != 0 {
		t.Fatalf("restricted facet = %d, want 0 for a group-less viewer", got)
	}

	// 组 A 能看到 m5，此时可见集合更大。
	visA := f.vis(f.groupA)
	res = f.search(t, visA, domain.SearchSpec{Limit: 10})
	if got := facetCount(res.Facets.Author, f.authorX); got != 4 {
		t.Fatalf("author X facet = %d, want 4 for group A", got)
	}
	if got := facetCount(res.Facets.Custom, f.restricted); got != 1 {
		t.Fatalf("restricted facet = %d, want 1 for group A", got)
	}
}

func TestSearchVisibleFacetTypesAreANDed(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{
		Filters: domain.Filters{
			Author: []domain.TagID{f.authorX},
			Work:   []domain.TagID{f.work2},
		},
		Limit: 10,
	})
	// 类型内 OR、类型间 AND：X AND W2 ⇒ 只有 m2。
	assertIDs(t, summaryIDs(res.Items), f.m2)

	// 同类型多选为 OR。
	res = f.search(t, f.vis(), domain.SearchSpec{
		Filters: domain.Filters{Author: []domain.TagID{f.authorX, f.authorY}},
		Limit:   10,
	})
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m3, f.m4, f.m6)
}

func TestSearchVisibleReturnsLimitPlusOneForPaging(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{PrefixTerms: []string{"mik"}, Limit: 2})
	if len(res.Items) != 3 {
		t.Fatalf("items = %d, want Limit+1 = 3", len(res.Items))
	}
	if res.TotalEstimate != 3 {
		t.Fatalf("total = %d, want 3", res.TotalEstimate)
	}
}

func TestSearchVisibleOrdersByUpdatedAtDescThenID(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	got := summaryIDs(res.Items)
	want := []domain.ModelID{f.m6, f.m4, f.m3, f.m2, f.m1}
	if len(got) != len(want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("items = %v, want %v (updated_at DESC, id ASC)", got, want)
		}
	}
}

func TestSearchVisibleCursorPagesWithoutGaps(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	first := f.search(t, vis, domain.SearchSpec{Limit: 2})
	if len(first.Items) != 3 {
		t.Fatalf("first page = %d items, want 3", len(first.Items))
	}
	after := &domain.CursorPosition{
		UpdatedAtMicro: micro(first.Items[1].UpdatedAt),
		ModelID:        first.Items[1].ID,
		UserID:         string(vis.UserID),
		PolicyEpoch:    vis.PolicyEpoch,
		CatalogEpoch:   vis.CatalogEpoch,
	}
	second := f.search(t, vis, domain.SearchSpec{Limit: 2, After: after})
	assertIDs(t, summaryIDs(second.Items), f.m3, f.m2, f.m1)
}

func TestSuggestVisible(t *testing.T) {
	f := newSearchFixture(t)
	ctx := context.Background()

	suggest := func(vis domain.VisibilityFilter, prefix string, types []domain.TagType) []domain.TagSuggestion {
		t.Helper()
		var out []domain.TagSuggestion
		err := f.db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			out, err = tx.Models().SuggestVisible(ctx, vis, prefix, types, 10)
			return err
		})
		if err != nil {
			t.Fatalf("SuggestVisible: %v", err)
		}
		return out
	}

	got := suggest(f.vis(), "x", []domain.TagType{domain.TagAuthor})
	if len(got) != 1 || got[0].TagID != f.authorX || got[0].Count != 3 {
		t.Fatalf("suggestions = %+v, want author X with count 3", got)
	}

	// 受限标签对无组用户没有联想（可见集合为空）。
	if got := suggest(f.vis(), "res", nil); len(got) != 0 {
		t.Fatalf("restricted tag leaked into suggestions: %+v", got)
	}
	if got := suggest(f.vis(f.groupA), "res", nil); len(got) != 1 || got[0].Count != 1 {
		t.Fatalf("group A suggestions = %+v, want restricted tag with count 1", got)
	}

	// 类型过滤生效。
	if got := suggest(f.vis(), "w", []domain.TagType{domain.TagAuthor}); len(got) != 0 {
		t.Fatalf("type filter ignored: %+v", got)
	}
}

// suggestGroupFixture 是「联想与分面同口径」的专用数据集：
//
//	组 A：A_1.0 / A_1.9 / A_1.10（代表版本 = 版本号最大的 A_1.10）
//	组 B：B_1.0 / B_2.0（代表版本 = B_2.0）
//	未分组：solo（group_id 保持 NULL，读路径按 model:<id> 自成一组）
//
// 标签与它挂在哪：
//
//	multi        A 三版本 + B 两版本 + solo ⇒ 版本数 6、组数 3（分面也数 3）
//	oldonly      只挂 A_1.0 与 A_1.9（都不是代表版本）⇒ 版本数 2、组数 1
//	allversions  挂 A 的三个版本（含代表版本）⇒ 版本数 3、组数 1
//	miku         只挂 solo（canonical = "miku"，全半角/大小写前缀归一用例）
//	初音未来      只挂 solo（CJK 前缀用例）
//
// 这三个标签合起来是计数口径的完整判据（round 13 的裁决：
// 「加上这个筛选会得到多少个组」）：
//   - oldonly 区分"按组但只数代表版本"（0）与"按组"（1）；
//   - allversions 区分"按组"（1）与"按版本"（3）；
//   - multi 区分"按组"（3）与"按版本"（6）。
//
// 只有同时钉住这三条，某一种口径被换掉时才不会"恰好也一样"。
type suggestGroupFixture struct {
	db *DB

	multi, oldOnly, allVersions, miku, cjk domain.TagID
}

func newSuggestGroupFixture(t *testing.T) *suggestGroupFixture {
	t.Helper()
	f := &suggestGroupFixture{
		db:          openTestDB(t),
		multi:       "tag-multi",
		oldOnly:     "tag-oldonly",
		allVersions: "tag-allversions",
		miku:        "tag-miku",
		cjk:         "tag-cjk",
	}
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		for _, tg := range []domain.Tag{
			{ID: f.multi, Type: domain.TagCustom, Name: "Multi", Canonical: "multi"},
			{ID: f.oldOnly, Type: domain.TagCustom, Name: "Old Only", Canonical: "oldonly"},
			{ID: f.allVersions, Type: domain.TagCustom, Name: "All Versions", Canonical: "allversions"},
			{ID: f.miku, Type: domain.TagCustom, Name: "Miku", Canonical: "miku"},
			{ID: f.cjk, Type: domain.TagCustom, Name: "初音未来", Canonical: "初音未来"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		type seed struct {
			id    domain.ModelID
			name  string
			group string
			label string
			sort  int64
			tags  []domain.TagID
			stamp int
		}
		seeds := []seed{
			{"a-1.0", "Group A_1.0", "suggest-a", "1.0", 1_000_000, []domain.TagID{f.multi, f.oldOnly, f.allVersions}, 0},
			{"a-1.9", "Group A_1.9", "suggest-a", "1.9", 1_900_000, []domain.TagID{f.multi, f.oldOnly, f.allVersions}, 1},
			{"a-1.10", "Group A_1.10", "suggest-a", "1.10", 10_100_000, []domain.TagID{f.multi, f.allVersions}, 2},
			{"b-1.0", "Group B_1.0", "suggest-b", "1.0", 1_000_000, []domain.TagID{f.multi}, 3},
			{"b-2.0", "Group B_2.0", "suggest-b", "2.0", 2_000_000, []domain.TagID{f.multi}, 4},
			// 未分组：不调 AssignGroup，行保持 group_id NULL。
			{"solo", "Solo Model", "", "", 0, []domain.TagID{f.multi, f.miku, f.cjk}, 5},
		}
		for _, s := range seeds {
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root", RelPath: string(s.id),
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: s.name, SearchKey: normalizeKey(s.name),
				State:     domain.ModelPublished,
				CreatedAt: testNow.Add(minutes(s.stamp)), UpdatedAt: testNow.Add(minutes(s.stamp)),
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			if s.group != "" {
				if err := tx.Models().AssignGroup(ctx, s.id, s.group, "Group "+s.group, s.label, s.sort,
					testNow.Add(minutes(s.stamp))); err != nil {
					return err
				}
			}
			if len(s.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, s.id, 1,
					domain.MetadataPatch{AddTags: s.tags}, testNow.Add(minutes(s.stamp))); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("suggest group fixture: %v", err)
	}
	return f
}

func (f *suggestGroupFixture) vis() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-1",
		Role:         domain.RoleViewer,
		PolicyEpoch:  3,
		CatalogEpoch: 5,
	}
}

// suggest 走端口上的 SuggestVisible（生产路径：模式由适配器自己探测）。
func (f *suggestGroupFixture) suggest(t *testing.T, prefix string) []domain.TagSuggestion {
	t.Helper()
	var out []domain.TagSuggestion
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		out, err = tx.Models().SuggestVisible(ctx, f.vis(), prefix, nil, 10)
		return err
	})
	if err != nil {
		t.Fatalf("SuggestVisible(%q): %v", prefix, err)
	}
	return out
}

// suggestMode 直接打内部实现，用来钉住"逐版本模式"那条分支（端口签名里没有
// spec.Ungrouped，见 search.go 里 SuggestVisible 的说明）。
func (f *suggestGroupFixture) suggestMode(t *testing.T, prefix string, grouped bool) []domain.TagSuggestion {
	t.Helper()
	var out []domain.TagSuggestion
	err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		var err error
		out, err = (&modelRepo{q: sqltx.q}).suggestVisible(ctx, f.vis(), prefix, nil, 10, grouped, grouped, nil)
		return err
	})
	if err != nil {
		t.Fatalf("suggestVisible(%q, grouped=%t): %v", prefix, grouped, err)
	}
	return out
}

// search 走端口上的 SearchVisible（默认模式：库里有组 ⇒ 收敛）。
func (f *suggestGroupFixture) search(t *testing.T, spec domain.SearchSpec) *domain.SearchResult {
	t.Helper()
	var res *domain.SearchResult
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, f.vis(), spec)
		return err
	})
	if err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return res
}

// facet 返回默认检索下某个自定义分面的计数（分面里没有这个标签时返回 0）。
func (f *suggestGroupFixture) facet(t *testing.T, tagID domain.TagID) int {
	t.Helper()
	return facetCount(f.search(t, domain.SearchSpec{Limit: 10}).Facets.Custom, tagID)
}

// TestFacetAndSuggestCountDistinctGroups 钉住"多组 ⇒ 按组计数"以及"联想与分面恒等"：
// multi 挂在 6 个版本、3 个组上，两边都必须是 3（按版本会是 6）。
//
// 为什么单独一条：这是"无关键词无筛选时联想计数与分面计数恒等"的最小断言，
// 两个实现（分面 / 联想）各自拼 SQL，任何一侧漏掉组键去重都会从这里露出来。
func TestFacetAndSuggestCountDistinctGroups(t *testing.T) {
	f := newSuggestGroupFixture(t)

	sugs := f.suggest(t, "mul")
	if len(sugs) != 1 || sugs[0].TagID != f.multi {
		t.Fatalf("suggestions = %+v, want exactly the multi tag", sugs)
	}
	if sugs[0].Count != 3 {
		t.Fatalf("multi suggest count = %d, want 3 groups（按版本会是 6）", sugs[0].Count)
	}
	if facet := f.facet(t, f.multi); facet != sugs[0].Count {
		t.Fatalf("multi: facet = %d != suggest %d（无关键词无筛选时必须恒等）", facet, sugs[0].Count)
	}
}

// TestFacetCountsTagOnNonRepresentativeVersion 钉住 round 13 的计数口径：
// **分面计数 = 「加上这个筛选会得到多少个组」**，统计对象是**未收敛**的可见集。
//
// 旧口径（round 12）数的是收敛后的代表版本行：oldonly 只挂在 A_1.0 / A_1.9 上，
// 而 A 的代表版本是 A_1.10 ⇒ 分面 0、联想里也彻底消失。可是点下去筛选能命中 1 个模型
// （筛选在收敛之前生效，命中集合 = {A_1.0, A_1.9}，收敛成 1 组）——「徽标 0 却筛出 1 行」。
//
// 新口径下同一个问题的两个问法必须同答案：分面 1、联想 1、筛选结果 1 组。
//
// 变异自检：把 COUNT(DISTINCT 组键) 改回"数代表版本行"，这里立刻红（1 → 0）。
func TestFacetCountsTagOnNonRepresentativeVersion(t *testing.T) {
	f := newSuggestGroupFixture(t)

	// 分面徽标：1（不是 0，也不是版本数 2）。
	if got := f.facet(t, f.oldOnly); got != 1 {
		t.Fatalf("oldonly facet = %d, want 1（按组计数：该标签挂在 1 个组的非代表版本上）", got)
	}

	// 联想：这个标签必须能被发现，且计数与分面相等。
	sugs := f.suggest(t, "old")
	if len(sugs) != 1 || sugs[0].TagID != f.oldOnly {
		t.Fatalf("oldonly suggestions = %+v, want exactly the oldonly tag", sugs)
	}
	if sugs[0].Count != 1 {
		t.Fatalf("oldonly suggest count = %d, want 1（与分面同一个口径）", sugs[0].Count)
	}
}

// TestSearchFilterByNonRepresentativeTagKeepsHitVersion 钉住「列表/代表版本的语义不变」：
// 分面计数改了，筛选语义没有改——按 oldonly 筛选仍然**命中任意版本**，
// 代表版本在命中的版本之间选（A_1.0 / A_1.9 ⇒ 1.9），而不是组的全局代表 A_1.10。
//
// 这条与 TestFacetCountsTagOnNonRepresentativeVersion 合起来才是完整的口径：
// 分面说"1"，筛选就必须给出 1 组、1 条 TotalEstimate，且那一条正是带这个标签的版本。
func TestSearchFilterByNonRepresentativeTagKeepsHitVersion(t *testing.T) {
	f := newSuggestGroupFixture(t)

	res := f.search(t, domain.SearchSpec{
		Filters: domain.Filters{Custom: []domain.TagID{f.oldOnly}},
		Limit:   10,
	})
	if len(res.Items) != 1 {
		t.Fatalf("items = %v, want exactly 1 collapsed row", summaryIDs(res.Items))
	}
	item := res.Items[0]
	// 代表版本必须是**命中集合里**版本号最大的那个，而不是组的全局代表 1.10（它没这个标签）。
	if item.ID != "a-1.9" || item.VersionLabel != "1.9" {
		t.Fatalf("representative = %s/%q, want a-1.9/\"1.9\"（命中集合里的代表版本）",
			item.ID, item.VersionLabel)
	}
	// versionCount 仍是"筛选后可见的版本数"，与命中版本数一致。
	if item.VersionCount != 2 {
		t.Fatalf("versionCount = %d, want 2（A_1.0 与 A_1.9 都带这个标签）", item.VersionCount)
	}
	// TotalEstimate（组数）必须等于分面徽标：这正是本轮要统一的那个等式。
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1", res.TotalEstimate)
	}
	if got := facetCount(res.Facets.Custom, f.oldOnly); got != res.TotalEstimate {
		t.Fatalf("facet(oldonly) = %d != total %d（分面计数必须等于筛选后的组数）",
			got, res.TotalEstimate)
	}
}

// TestFacetCountsGroupsNotVersions 钉住"按组而不是按版本"：
// allversions 挂在 A 的全部三个版本上，按版本数会得到 3，按组数只有 1。
//
// 变异自检：把 COUNT(DISTINCT 组键) 换成 COUNT(*)，这里立刻红（1 → 3）。
func TestFacetCountsGroupsNotVersions(t *testing.T) {
	f := newSuggestGroupFixture(t)

	if got := f.facet(t, f.allVersions); got != 1 {
		t.Fatalf("allversions facet = %d, want 1（同一个组挂了 3 个版本 ⇒ 1 组）", got)
	}

	// 联想同口径。
	sugs := f.suggest(t, "allver")
	if len(sugs) != 1 || sugs[0].TagID != f.allVersions || sugs[0].Count != 1 {
		t.Fatalf("allversions suggestions = %+v, want count 1 (per group)", sugs)
	}

	// 筛选后的组数同样是 1，且代表版本回到组内版本号最大的 A_1.10（三个版本全都命中）。
	res := f.search(t, domain.SearchSpec{
		Filters: domain.Filters{Custom: []domain.TagID{f.allVersions}},
		Limit:   10,
	})
	if len(res.Items) != 1 || res.Items[0].ID != "a-1.10" || res.Items[0].VersionCount != 3 {
		t.Fatalf("filtered items = %v, want a-1.10 with versionCount 3", summaryIDs(res.Items))
	}
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1 (groups, not versions)", res.TotalEstimate)
	}
}

// TestFacetCountsWithoutGroupsStayPerRow 是空组库的回归：库里一个组都没有时，
// "未收敛集合"与"收敛集合"是同一批行（每行自成一组），所以：
//   - 默认（收敛）模式必须与 grouped=false 逐字段一致；
//   - 计数退化成"每行 1"，与按行统计的另一条路径（CountVisibleWithTag）相等。
//
// 这条同时守住"不要多付代价"：空组库上若还去算组键列/DISTINCT，数字不会变，
// 但每次分面都会白扫一遍——那种回退只有 SQL 形状能看出，见
// TestSearchProbesGroupsOncePerRequest（断言空组库上分面查询里没有 DISTINCT 组键）。
func TestFacetCountsWithoutGroupsStayPerRow(t *testing.T) {
	f := newSearchFixture(t) // 该 fixture 从不调 AssignGroup：整个库没有组
	vis := f.vis()

	def := f.search(t, vis, domain.SearchSpec{Limit: 10})
	ung := f.search(t, vis, domain.SearchSpec{Limit: 10, Ungrouped: true})

	if !reflect.DeepEqual(def.Facets, ung.Facets) {
		t.Fatalf("facets differ:\n default   = %+v\n grouped=false = %+v", def.Facets, ung.Facets)
	}
	if len(def.Items) == 0 {
		t.Fatal("fixture returned no items; the assertion below would be vacuous")
	}

	// 与按行统计的独立路径对齐：无组时"组数"就是"行数"。
	repo := &modelRepo{q: f.db.sql}
	for _, tc := range []struct {
		name  string
		tag   domain.TagID
		facet []domain.FacetCount
	}{
		{"author X", f.authorX, def.Facets.Author},
		{"work W1", f.work1, def.Facets.Work},
	} {
		rows, err := repo.CountVisibleWithTag(context.Background(), vis, tc.tag)
		if err != nil {
			t.Fatalf("CountVisibleWithTag(%s): %v", tc.name, err)
		}
		if got := facetCount(tc.facet, tc.tag); got != rows {
			t.Fatalf("%s: facet = %d, want %d（无组库上组数 == 行数）", tc.name, got, rows)
		}
	}
}

// TestSuggestUngroupedModeCountsVersions 钉住"逐版本模式"那条分支（端口签名里没有
// spec.Ungrouped，只能直接打内部实现）：`grouped=false` 时一行一个版本，计数回到按版本。
//
// 为什么保留这条：本轮改的是"有组时数哪些行"，而逐版本模式本来就该数版本——
// 它是同一段代码里另一条分支，改错方向（把 DISTINCT 组键也塞进逐版本路径）会在这里红。
func TestSuggestUngroupedModeCountsVersions(t *testing.T) {
	f := newSuggestGroupFixture(t)

	if ug := f.suggestMode(t, "mul", false); len(ug) != 1 || ug[0].Count != 6 {
		t.Fatalf("ungrouped suggestions = %+v, want multi with count 6 versions", ug)
	}
}

// TestSuggestVisiblePrefixNormalized 钉住前缀归一与 MariaDB 一致（都走 textnorm.Normalize）。
//
// canonical 本身就是 textnorm.Normalize 的产物（NFKC + casefold + 空白折叠），
// 所以前缀也必须用同一实现：strings.ToLower 只能折叠 ASCII，"ＭＩＫＵ"（全角）
// 会变成 "ｍｉｋｕ" 而永远命中不了 canonical "miku"。
func TestSuggestVisiblePrefixNormalized(t *testing.T) {
	f := newSuggestGroupFixture(t)

	cases := []struct {
		name   string
		prefix string
		tag    domain.TagID
	}{
		{"全角大写", "ＭＩＫＵ", f.miku},
		{"半角大写", "MIKU", f.miku},
		{"半角小写", "mik", f.miku},
		{"中文前缀", "初", f.cjk},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := f.suggest(t, c.prefix)
			if len(got) != 1 || got[0].TagID != c.tag {
				t.Fatalf("suggest(%q) = %+v, want exactly tag %s", c.prefix, got, c.tag)
			}
		})
	}
}

func (f *searchFixture) vis(groups ...domain.GroupID) domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-1",
		Role:         domain.RoleViewer,
		GroupIDs:     groups,
		PolicyEpoch:  3,
		CatalogEpoch: 5,
	}
}

func summaryIDs(items []domain.ModelSummary) []domain.ModelID {
	out := make([]domain.ModelID, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func facetCount(counts []domain.FacetCount, id domain.TagID) int {
	for _, c := range counts {
		if c.TagID == id {
			return c.Count
		}
	}
	return 0
}

func minutes(n int) time.Duration { return time.Duration(n) * time.Minute }

// TestHasAnyGroupProbe 钉住探测 SQL 本身：空库/无组库为 false，一旦有行带 group_id 即为 true。
//
// 这条探测决定默认模式走收敛还是逐版本（见 search.go 的 hasAnyGroup）：
// 反过来（有组却返回 false）会让同组多个版本各自成行；正过去错（无组却返回 true）
// 只是白付聚合代价、结果仍对——但两个方向都用例钉住更省心。
func TestHasAnyGroupProbe(t *testing.T) {
	f := newSearchFixture(t) // 该 fixture 从不调 AssignGroup：整个库没有组
	ctx := context.Background()
	repo := &modelRepo{q: f.db.sql}

	if got, err := repo.hasAnyGroup(ctx); err != nil {
		t.Fatalf("hasAnyGroup (empty): %v", err)
	} else if got {
		t.Fatal("hasAnyGroup = true on a catalog without groups")
	}

	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, f.m1, "probe group", "Probe", "1.0", 1_000_000_000_000, testNow)
	}); err != nil {
		t.Fatalf("AssignGroup: %v", err)
	}

	if got, err := repo.hasAnyGroup(ctx); err != nil {
		t.Fatalf("hasAnyGroup (after assign): %v", err)
	} else if !got {
		t.Fatal("hasAnyGroup = false after a model was assigned to a group")
	}
}

// TestSearchWithoutGroupsMatchesUngrouped 钉住「库里没有任何组时，默认（收敛）模式与
// 逐版本模式逐字段相同」。
//
// 为什么必须一样：入口的探测（hasAnyGroup）在无组时直接把默认模式改走逐版本快路径
// ——那是恒等变换的等价替换（T11 的性能裁决）。若哪天有人把这条快路径改成"少算一点"
// （例如顺手跳过分面），这里会立刻红。
func TestSearchWithoutGroupsMatchesUngrouped(t *testing.T) {
	f := newSearchFixture(t) // 整个库没有组：收敛是恒等变换
	vis := f.vis()

	def := f.search(t, vis, domain.SearchSpec{Limit: 10})
	ung := f.search(t, vis, domain.SearchSpec{Limit: 10, Ungrouped: true})

	if len(def.Items) == 0 {
		t.Fatal("fixture has no visible models")
	}
	if len(def.Items) != len(ung.Items) {
		t.Fatalf("items = %d vs %d (default vs ungrouped)", len(def.Items), len(ung.Items))
	}
	for i := range def.Items {
		if !reflect.DeepEqual(def.Items[i], ung.Items[i]) {
			t.Fatalf("items[%d] differ:\n default   = %+v\n ungrouped = %+v", i, def.Items[i], ung.Items[i])
		}
	}
	if !reflect.DeepEqual(def.Facets, ung.Facets) {
		t.Fatalf("facets differ:\n default   = %+v\n ungrouped = %+v", def.Facets, ung.Facets)
	}
	if def.TotalEstimate != ung.TotalEstimate {
		t.Fatalf("total = %d vs %d (default vs ungrouped)", def.TotalEstimate, ung.TotalEstimate)
	}

	// 无组时每行自成一组：组键是 model:<id>、versionCount 恰好 1（这也是"收敛恒等"的
	// 直接表述，顺带证明默认模式确实没把两行并成一行）。
	for _, it := range def.Items {
		if want := "model:" + string(it.ID); it.GroupKey != want {
			t.Fatalf("%s groupKey = %q, want %q", it.ID, it.GroupKey, want)
		}
		if it.VersionCount != 1 {
			t.Fatalf("%s versionCount = %d, want 1 (no groups in the catalog)", it.ID, it.VersionCount)
		}
	}

	// 关键词 / 分面筛选路径同样要一致（它们各自走一次 visibleSetSQL）。
	kw := domain.SearchSpec{PrefixTerms: []string{"mik"}, Limit: 10}
	kwUng := domain.SearchSpec{PrefixTerms: []string{"mik"}, Limit: 10, Ungrouped: true}
	if a, b := f.search(t, vis, kw), f.search(t, vis, kwUng); !reflect.DeepEqual(a.Items, b.Items) ||
		!reflect.DeepEqual(a.Facets, b.Facets) || a.TotalEstimate != b.TotalEstimate {
		t.Fatalf("keyword path differs:\n default   = %+v\n ungrouped = %+v", a, b)
	}
}

// recordingQuerier 记录经过仓储的每条 SQL，供"探测只做一次""是否跳过收敛"这类
// **行为**断言使用（等价性断言无法区分"收敛"与"恒等收敛"：两者结果一样）。
//
// 与 mariadb 包里的同名 helper 同形：包住真实 querier，只旁听不拦截。
type recordingQuerier struct {
	querier
	queries []string
}

func (q *recordingQuerier) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	q.queries = append(q.queries, query)
	return q.querier.ExecContext(ctx, query, args...)
}

func (q *recordingQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.queries = append(q.queries, query)
	return q.querier.QueryContext(ctx, query, args...)
}

func (q *recordingQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	q.queries = append(q.queries, query)
	return q.querier.QueryRowContext(ctx, query, args...)
}

// countMatching 返回包含给定片段的语句条数。
func (q *recordingQuerier) countMatching(fragment string) int {
	n := 0
	for _, query := range q.queries {
		if strings.Contains(query, fragment) {
			n++
		}
	}
	return n
}

// TestSuggestSkipsCollapseWithoutGroups 是**行为**断言（结果断言不够：无组库上
// "按组计数"与"按版本计数"逐字节相同，只有 SQL 形状能区分）：
//
//   - 无组库：联想不做任何分组聚合（探测 1 次 → 逐版本可见集 + COUNT(*)），
//     不白付一次全量聚合，也不碰组标签索引；
//   - 有组库：联想在**收敛后的组键集合**上 JOIN model_group_tags 计数
//     （round 13-A2 的实现；去重成本在写入侧，见 group_tags.go）。
//
// 为什么值得一条用例：这条探测是联想的**唯一**性能裁决（T11 的结论：无组时收敛是
// 恒等变换但代价不是），退回去只会表现为"某个库上联想慢"，用例看不出症状。
func TestSuggestSkipsCollapseWithoutGroups(t *testing.T) {
	const (
		probeMarker    = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker    = `GROUP BY v.gk`
		distinctMarker = `COUNT(DISTINCT COALESCE(m.group_id`
		suggestShape   = `tags t`
	)

	run := func(t *testing.T, db *DB, prefix string) *recordingQuerier {
		t.Helper()
		rec := &recordingQuerier{}
		if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
			sqltx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			rec.querier = sqltx.q
			vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}
			_, err := (&modelRepo{q: rec}).SuggestVisible(ctx, vis, prefix, nil, 10)
			return err
		}); err != nil {
			t.Fatalf("SuggestVisible: %v", err)
		}
		return rec
	}

	t.Run("无组库：不收敛也不去重", func(t *testing.T) {
		f := newSearchFixture(t) // 该 fixture 不写 group_id
		rec := run(t, f.db, "x")
		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1", got)
		}
		if got := rec.countMatching(suggestShape); got != 1 {
			t.Fatalf("suggest queries = %d, want 1", got)
		}
		if got := rec.countMatching(groupMarker); got != 0 {
			t.Fatalf("collapsed suggest queries = %d, want 0 on an un-grouped db", got)
		}
		if got := rec.countMatching(distinctMarker); got != 0 {
			t.Fatalf("distinct-group suggest queries = %d, want 0 on an un-grouped db", got)
		}
		// 空组库不碰组标签索引：每行自成一组，数 model_tags 就够了。
		if got := rec.countMatching(`model_group_tags`); got != 0 {
			t.Fatalf("group-tag-index queries = %d, want 0 on an un-grouped db", got)
		}
	})

	t.Run("有组库：查组标签索引", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		rec := run(t, f.db, "mul")
		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1", got)
		}
		// 计数口径：收敛后的组键集合 JOIN model_group_tags，COUNT(*) 就是组数。
		if got := rec.countMatching(`model_group_tags`); got != 1 {
			t.Fatalf("group-tag-index suggest queries = %d, want 1 (按组计数走索引)", got)
		}
		if got := rec.countMatching(groupMarker); got != 1 {
			t.Fatalf("collapsed suggest queries = %d, want 1 (统计输入是收敛后的组键集合)", got)
		}
		// 这个 fixture 没有"组内不可见成员"，H 为空 ⇒ 只需要一段索引聚合（
		// 有 H 时才是"索引 + 逐版本精确"两段，见 TestGroupTagIndexSkipsInvisibleVersions）。
		if got := rec.countMatching(`UNION ALL`); got != 0 {
			t.Fatalf("union queries = %d, want 0（没有不可见成员时不该多付修正段）", got)
		}
		// 不该再出现"整份未收敛可见集现算"的旧形状。
		if got := rec.countMatching(`mt.model_id IN (SELECT v.id`); got != 0 {
			t.Fatalf("exact-only suggest queries = %d, want 0（旧口径已被索引+修正替代）", got)
			// 前缀驱动：suggest 的查询里 `tags t1` 必须出现在 `model_group_tags` **之前**。
			// 反过来（从组集合出发）等于扫全库 (组, 标签) 行，前缀就失效了（实测 135 ms vs ~30 ms）。
			var suggestSQL string
			for _, q := range rec.queries {
				if strings.Contains(q, "canonical LIKE") && strings.Contains(q, "model_group_tags") {
					suggestSQL = q
				}
			}
			if suggestSQL == "" {
				t.Fatal("没找到联想的索引查询（形状断言会空转）")
			}
			ti, gi := strings.Index(suggestSQL, "tags t1"), strings.Index(suggestSQL, "model_group_tags")
			if ti < 0 || gi < 0 || ti > gi {
				t.Fatalf("联想查询不是前缀驱动（tags@%d, model_group_tags@%d）：\n%s", ti, gi, suggestSQL)
			}
		}
	})
}

// TestSearchProbesGroupsOncePerRequest 是**行为**断言（等价性断言不够：无组库上
// "收敛"与"恒等收敛"结果一样，只有 SQL 形状能区分）：
//
//   - 无组库 + 默认模式 → 探测恰好 1 次，且 1+5+1=7 条派生表都**不含**分组聚合、
//     也不含 DISTINCT 组键（跳过收敛与去重：此时"组数"就是"行数"）；
//   - 有组库 + 默认模式 → 探测仍恰好 1 次：列表、总数与五个分面都用**收敛后的组键集合**
//     （7 条分组聚合），分面/联想的计数由 model_group_tags 的 JOIN 给出（5 条），
//     不再现算 `COUNT(DISTINCT 组键)`；
//   - `Ungrouped=true` → **不探测**（与 MariaDB 同形：这条旧快路径不需要知道库里有组）。
//
// 为什么条数与 MariaDB 不同：SQLite 的分面是"每个类型一条查询"（5 条，
// 见 facetCounts 的注释），MariaDB 把未筛选的分面合并成一条，所以那边是 2 + 1。
// 这里断言的是"同样的 SQL 形状出现了几次"，条数差异是已知且写明的。
func TestSearchProbesGroupsOncePerRequest(t *testing.T) {
	const (
		probeMarker    = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker    = `GROUP BY v.gk`
		distinctMarker = `COUNT(DISTINCT v.gk)`
		indexMarker    = `model_group_tags`
		ungroupedShape = `1 AS version_count`
		// 默认模式的派生表条数：列表 1 + 分面 5 + 总数 1，以及按组收敛/按组键去重各几条。
		wantShapedQueries   = 7
		wantCollapsedGroups = 6 // 列表（含总数窗口）+ 五个分面（每类型一条）
		wantIndexedQueries  = 5 // 五个分面各一条
	)

	run := func(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec) *recordingQuerier {
		t.Helper()
		rec := &recordingQuerier{}
		if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
			sqltx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			rec.querier = sqltx.q
			repo := &modelRepo{q: rec}
			_, err := repo.SearchVisible(ctx, vis, spec)
			return err
		}); err != nil {
			t.Fatalf("SearchVisible: %v", err)
		}
		return rec
	}

	t.Run("无组库：探测一次且跳过收敛", func(t *testing.T) {
		f := newSearchFixture(t) // 该 fixture 不写 group_id
		rec := run(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})

		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1 per request", got)
		}
		if got := rec.countMatching(groupMarker); got != 0 {
			t.Fatalf("collapsed queries = %d, want 0 on an un-grouped db (收敛应当被跳过)", got)
		}
		if got := rec.countMatching(distinctMarker); got != 0 {
			t.Fatalf("group-key queries = %d, want 0 on an un-grouped db (去重也应当被跳过)", got)
		}
		if got := rec.countMatching(ungroupedShape); got != wantShapedQueries {
			t.Fatalf("ungrouped-shaped queries = %d, want %d (items + facets(5) + count)",
				got, wantShapedQueries)
		}
	})

	t.Run("有组库：探测一次，列表/总数/分面都用收敛集合", func(t *testing.T) {
		f := newVersionGroupFixture(t)
		rec := run(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})

		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1 per request", got)
		}
		// 列表与总数合并成一条（窗口列带 total）：所以收敛聚合是 items+facet(5)=6，
		// 不再是 items+count+facet(5)=7。
		if got := rec.countMatching(groupMarker); got != wantCollapsedGroups {
			t.Fatalf("collapsed queries = %d, want %d (items + facets)", got, wantCollapsedGroups)
		}
		// 合并的证据：列表查询带窗口列，且本请求不再有独立的 COUNT(*) 总数查询。
		if got := rec.countMatching(`COUNT(*) OVER () AS total`); got != 1 {
			t.Fatalf("window-total queries = %d, want 1（列表与总数合并成一次扫描）", got)
		}
		if got := rec.countMatching(`SELECT COUNT(*) FROM (SELECT grp.rep_id`); got != 0 {
			t.Fatalf("separate total queries = %d, want 0（总数已由窗口带出）", got)
		}
		// 分面的计数来自组标签索引：五条分面查询各 JOIN 一次 model_group_tags。
		if got := rec.countMatching(indexMarker); got != wantIndexedQueries {
			t.Fatalf("group-tag-index queries = %d, want %d (五个分面各一条)", got, wantIndexedQueries)
		}
		// 旧口径的两种形状都不该再出现：现算去重（COUNT(DISTINCT 组键)）与未收敛集合。
		if got := rec.countMatching(distinctMarker); got != 0 {
			t.Fatalf("distinct-group queries = %d, want 0 (索引已去重)", got)
		}
		if got := rec.countMatching(ungroupedShape); got != 0 {
			t.Fatalf("ungrouped-shaped queries = %d, want 0 (分面不再数未收敛集合)", got)
		}
	})

	t.Run("逐版本模式：不探测", func(t *testing.T) {
		f := newVersionGroupFixture(t) // 有组库也不该探：这条路本来就不收敛
		rec := run(t, f.db, f.vis(), domain.SearchSpec{Limit: 10, Ungrouped: true})

		if got := rec.countMatching(probeMarker); got != 0 {
			t.Fatalf("group probe ran %d times on the Ungrouped path, want 0 "+
				"(与 MariaDB 同形：已 Ungrouped 就不探)", got)
		}
		if got := rec.countMatching(ungroupedShape); got != wantShapedQueries {
			t.Fatalf("ungrouped-shaped queries = %d, want %d", got, wantShapedQueries)
		}
		if got := rec.countMatching(distinctMarker); got != 0 {
			t.Fatalf("group-key queries = %d, want 0 on the Ungrouped path", got)
		}
	})
}

// TestSearchListAndTotalMerged 钉住「列表与总数合并成一次扫描」的语义：
//   - TotalEstimate 仍是**组数**：与独立的 countVisible 逐值相等，且游标翻页时恒定；
//   - Items 仍是代表版本行：逐页走完，无重复、无缺口，覆盖全部组；
//   - 深翻页正确（游标 + 收敛 + 窗口 total 三者一起用）。
//
// 变异自检：把 total 改成"只数本页"（或 len(items)）会让第一条断言立刻红。
func TestSearchListAndTotalMerged(t *testing.T) {
	const pageSize = 1 // 仓端口返回 Limit+1 条（供调用方判页），所以 1 条/页最能暴露缺口
	f := newSuggestGroupFixture(t)
	vis := f.vis()

	var merged *domain.SearchResult
	var wantTotal int
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		repo := &modelRepo{q: sqltx.q}
		var err error
		merged, err = repo.SearchVisible(ctx, vis, domain.SearchSpec{Limit: pageSize})
		if err != nil {
			return err
		}
		wantTotal, err = repo.countVisible(ctx, vis, domain.SearchSpec{Limit: pageSize})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}

	// 1. total 与独立计数一致（= 收敛后的组数，不是本页行数）。
	if merged.TotalEstimate != wantTotal {
		t.Fatalf("TotalEstimate = %d, want %d（合并后仍必须是组数，不是本页条数）",
			merged.TotalEstimate, wantTotal)
	}
	if merged.TotalEstimate <= len(merged.Items) {
		t.Fatalf("TotalEstimate = %d <= 本页 %d 行：用例需要至少两页才能测出\"总数\"",
			merged.TotalEstimate, len(merged.Items))
	}

	// 2. 逐页走完：total 恒定、无重复、无缺口。
	seen := map[domain.ModelID]bool{}
	var cursor *domain.CursorPosition
	for page := 0; page < 10; page++ {
		var res *domain.SearchResult
		if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
			sqltx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			var err error
			res, err = (&modelRepo{q: sqltx.q}).SearchVisible(ctx, vis,
				domain.SearchSpec{Limit: 3, After: cursor})
			return err
		}); err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if res.TotalEstimate != wantTotal {
			t.Fatalf("page %d: TotalEstimate = %d, want %d（翻页时总数必须恒定）",
				page, res.TotalEstimate, wantTotal)
		}
		if len(res.Items) == 0 {
			break
		}
		// 仓端口返回 Limit+1 条：只消费前 pageSize 条，并用第 pageSize 条做游标。
		consume := res.Items
		hasNext := len(consume) > pageSize
		if hasNext {
			consume = consume[:pageSize]
		}
		for _, it := range consume {
			if seen[it.ID] {
				t.Fatalf("page %d: 重复行 %s（游标翻页出现重叠）", page, it.ID)
			}
			seen[it.ID] = true
		}
		last := consume[len(consume)-1]
		if !hasNext {
			break
		}
		cursor = &domain.CursorPosition{
			UpdatedAtMicro: micro(last.UpdatedAt), ModelID: last.ID,
			UserID: string(vis.UserID), PolicyEpoch: vis.PolicyEpoch, CatalogEpoch: vis.CatalogEpoch,
		}
	}
	if len(seen) != wantTotal {
		t.Fatalf("逐页合计 %d 行, want %d（有缺口）", len(seen), wantTotal)
	}
}
