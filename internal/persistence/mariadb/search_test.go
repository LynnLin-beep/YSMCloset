package mariadb

import (
	"context"
	"database/sql"
	"reflect"
	"strings"
	"testing"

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
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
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
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return res
}

func TestSearchVisiblePrefix(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	res := f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"mik"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m6)

	// 前缀必须锚定词首：内层子串不命中（与 FTS5 的 "term"* 语义一致）。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"atsune"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("infix term matched: %v", summaryIDs(res.Items))
	}

	// 整词命中同样成立（mikan 的整词就是 mik+an，前缀 mik 覆盖）。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"mikan"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m6)
}

func TestSearchVisibleCJKLiteralSubstring(t *testing.T) {
	f := newSearchFixture(t)
	res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"小狐"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m3)

	// 日文同样走字面分支（二元组）。
	res = f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"ミク"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m4)

	// 单字 CJK 查询：1-gram 词元覆盖 sqlite 的 LIKE '%狐%'。
	res = f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"狐"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m3)
	res = f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"丸"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m3)

	// 两字组成一个不存在的二元组：不命中（sqlite 的 LIKE 也不命中）。
	res = f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"狐小"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("reversed bigram matched: %v", summaryIDs(res.Items))
	}
}

func TestSearchVisibleShortLiteralAndMixed(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	// 短词（<3 字符）由 parser 归到字面分支，用 1-gram/2-gram 覆盖。
	res := f.search(t, vis, domain.SearchSpec{CJKLiterals: []string{"mi"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m6)

	// 单字符 ASCII 字面（sqlite 走 LIKE '%m%'）。
	res = f.search(t, vis, domain.SearchSpec{CJKLiterals: []string{"k"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m6)

	// 关键词 + 分面同时命中：作者 X 且 mikan 前缀。
	res = f.search(t, vis, domain.SearchSpec{
		PrefixTerms: []string{"mikan"},
		Filters:     domain.Filters{Author: []domain.TagID{f.authorX}},
		Limit:       10,
	})
	assertIDs(t, summaryIDs(res.Items), f.m6)

	// 关键词命中但分面不命中：mikan 作者是 X，用 Y 筛应无结果。
	res = f.search(t, vis, domain.SearchSpec{
		PrefixTerms: []string{"mikan"},
		Filters:     domain.Filters{Author: []domain.TagID{f.authorY}},
		Limit:       10,
	})
	if len(res.Items) != 0 {
		t.Fatalf("keyword+facet intersection leaked: %v", summaryIDs(res.Items))
	}
}

func TestSearchVisibleLiteralIsNotQuerySyntax(t *testing.T) {
	f := newSearchFixture(t)
	// 引号、星号、减号在字面分支里必须按普通字符处理：不报语法错误，也不放宽匹配。
	for _, raw := range []string{`"mik`, `mik*`, `-mik`} {
		if res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{raw}, Limit: 10}); res == nil {
			t.Fatalf("nil result for %q", raw)
		}
	}
	// 字面分支不解释通配符：`%` 是普通字符，且词元表里不存在这种词元 ⇒ 无命中。
	if res := f.search(t, f.vis(), domain.SearchSpec{CJKLiterals: []string{"%"}, Limit: 10}); len(res.Items) != 0 {
		t.Fatalf("LIKE wildcard was not escaped: %v", summaryIDs(res.Items))
	}
	// 前缀词里的引号只影响参数转义，不能让查询失败。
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
	res = f.search(t, f.vis(f.groupA), domain.SearchSpec{Limit: 10})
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

	suggest := func(vis domain.VisibilityFilter, prefix string, types []domain.TagType) []domain.TagSuggestion {
		t.Helper()
		var out []domain.TagSuggestion
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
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

	// 受限标签对无组用户没有联想（可见集合里没有它）。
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
	// 大小写不同但归一等价的前缀仍然命中（前缀归一 = textnorm.Normalize，两后端同一实现）。
	if got := suggest(f.vis(), "X", []domain.TagType{domain.TagAuthor}); len(got) != 1 {
		t.Fatalf("uppercase prefix did not match: %+v", got)
	}
}

// suggestGroupFixture 是「联想与分面同口径」（round 12）的专用数据集：
//
//	组 A：A_1.0 / A_1.9 / A_1.10（代表版本 = 版本号最大的 A_1.10）
//	组 B：B_1.0 / B_2.0（代表版本 = B_2.0）
//	未分组：solo（group_id 保持 NULL，读路径按 model:<id> 自成一组）
//
// 标签与它挂在哪：
//
//	multi    A 三版本 + B 两版本 + solo ⇒ 版本数 6、组数 3（分面也数 3）
//	oldonly  只挂 A_1.0 与 A_1.9（都不是代表版本）⇒ 版本数 2、组数 0（分面里没有它）
//	miku     只挂 solo（canonical = "miku"，全半角/大小写前缀归一用例）
//	初音未来  只挂 solo（CJK 前缀用例）
//
// oldonly 是这一组断言的关键：只有"按组计数"才能与分面一致，按版本计数会得到 2，
// 而分面里那个标签根本不存在（0）。
type suggestGroupFixture struct {
	db *DB

	multi, oldOnly, miku, cjk domain.TagID
}

func newSuggestGroupFixture(t *testing.T) *suggestGroupFixture {
	t.Helper()
	f := &suggestGroupFixture{
		db:      openTestDB(t),
		multi:   "tag-multi",
		oldOnly: "tag-oldonly",
		miku:    "tag-miku",
		cjk:     "tag-cjk",
	}
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		for _, tg := range []domain.Tag{
			{ID: f.multi, Type: domain.TagCustom, Name: "Multi", Canonical: "multi"},
			{ID: f.oldOnly, Type: domain.TagCustom, Name: "Old Only", Canonical: "oldonly"},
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
			{"a-1.0", "Group A_1.0", "suggest-a", "1.0", 1_000_000, []domain.TagID{f.multi, f.oldOnly}, 0},
			{"a-1.9", "Group A_1.9", "suggest-a", "1.9", 1_900_000, []domain.TagID{f.multi, f.oldOnly}, 1},
			{"a-1.10", "Group A_1.10", "suggest-a", "1.10", 10_100_000, []domain.TagID{f.multi}, 2},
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
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		var err error
		out, err = (&modelRepo{q: mtx.q}).suggestVisible(ctx, f.vis(), prefix, nil, 10, grouped)
		return err
	})
	if err != nil {
		t.Fatalf("suggestVisible(%q, grouped=%t): %v", prefix, grouped, err)
	}
	return out
}

// facet 返回默认检索下某个自定义分面的计数（分面里没有这个标签时返回 0）。
func (f *suggestGroupFixture) facet(t *testing.T, tagID domain.TagID) int {
	t.Helper()
	var res *domain.SearchResult
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, f.vis(), domain.SearchSpec{Limit: 10})
		return err
	})
	if err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return facetCount(res.Facets.Custom, tagID)
}

// TestSuggestVisibleCountsGroupsLikeFacets 钉住「联想与分面同口径」（round 12 的裁决）：
//
// 收敛模式（库里有组、spec.Ungrouped=false）下，联想按**组**计数，与分面用同一份
// visibleSetSQL（rep_id 集合）。所以：
//   - multi（挂 6 个版本、3 个组）在联想里是 3，不是 6，且等于分面的 3；
//   - oldonly（只挂非代表版本）在联想里与分面一致地"不存在"（0），而不是版本的 2；
//   - 逐版本模式（Ungrouped=true 会走的那条分支）恢复按版本计数：multi = 6。
//
// 变异自检：把按组计数改回按版本计数，第一条断言立刻红（3 → 6）。
func TestSuggestVisibleCountsGroupsLikeFacets(t *testing.T) {
	f := newSuggestGroupFixture(t)

	got := f.suggest(t, "mul")
	if len(got) != 1 || got[0].TagID != f.multi {
		t.Fatalf("suggestions = %+v, want exactly the multi tag", got)
	}
	if got[0].Count != 3 {
		t.Fatalf("multi count = %d, want 3 groups (库里有组 ⇒ 收敛口径)", got[0].Count)
	}
	if want := f.facet(t, f.multi); got[0].Count != want {
		t.Fatalf("multi: suggest count %d != facet count %d (必须同口径)", got[0].Count, want)
	}

	// 只挂在非代表版本上的标签：分面里没有它，联想里也不该有（口径一致）。
	if old := f.suggest(t, "old"); len(old) != 0 {
		t.Fatalf("oldonly suggestions = %+v, want none (非代表版本的标签与分面同口径地不出现)", old)
	}
	if want := f.facet(t, f.oldOnly); want != 0 {
		t.Fatalf("oldonly facet = %d, want 0 (分面只数代表版本)", want)
	}

	// 逐版本模式（Ungrouped=true 走的同一条分支）：恢复按版本计数。
	if ug := f.suggestMode(t, "mul", false); len(ug) != 1 || ug[0].Count != 6 {
		t.Fatalf("ungrouped suggestions = %+v, want multi with count 6 versions", ug)
	}
}

// TestSuggestVisiblePrefixNormalized 钉住前缀归一与 SQLite 一致（都走 textnorm.Normalize）。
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

// TestKnownDeviationCrossWordBigram 钉住二元组方案唯一的已知偏差：
// 模型含「一二」「二三」两个**不同词**时，查询「一二三」会误命中，
// 而 sqlite 的 LIKE '%一二三%' 不会。
//
// 这条断言是**故意**的：将来修改词元算法（例如引入真正的分词或 n-gram 位置）时，
// 必须连同这条测试一起改，让偏差是被有意识地消除，而不是悄悄漂移。
func TestKnownDeviationCrossWordBigram(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-numbers", "一二 二三", domain.ModelPublished)

	vis := domain.VisibilityFilter{UserID: "u", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{
			CJKLiterals: []string{"一二三"}, Limit: 10,
		})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	if len(res.Items) != 1 || res.Items[0].ID != "model-numbers" {
		t.Fatalf("cross-word bigrams = %v, want the documented false positive (model-numbers)",
			summaryIDs(res.Items))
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

// TestKeywordDoesNotMatchTagNames 钉住「关键词只索引显示名」这条等价性约束：
// sqlite 的 models_fts 只索引 display_name/search_key，标签只参与分面。
// 若哪天把标签名也写进 model_terms，这里会立刻变红。
func TestKeywordDoesNotMatchTagNames(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	// 标签 "Restricted" / 作者 "X" 都不是任何模型的显示名片段。
	res := f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"restricted"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("tag name leaked into keyword search: %v", summaryIDs(res.Items))
	}
	// m5（hidden fox）带 author=X 标签，但显示名里没有 "miku" 以外的标签词。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"w1"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("work tag leaked into keyword search: %v", summaryIDs(res.Items))
	}
	// 标签确实参与分面（同一份数据、同一可见集）。
	res = f.search(t, vis, domain.SearchSpec{Filters: domain.Filters{Author: []domain.TagID{f.authorX}}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m1, f.m2, f.m6)
}

// TestSearchVisibleMultiplePrefixTermsAreANDed 多词查询是 AND（与 FTS5 的
// `"a"* AND "b"*` 一致）：显示名里必须同时出现每个词的前缀。
func TestSearchVisibleMultiplePrefixTermsAreANDed(t *testing.T) {
	f := newSearchFixture(t)
	vis := f.vis()

	// "miku" 与 "hatsu" 都在 m1 的显示名里。
	res := f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"miku", "hatsu"}, Limit: 10})
	assertIDs(t, summaryIDs(res.Items), f.m1)

	// "miku" 命中 m1/m2/m6，但 "hatsu" 只出现在 m1："类型内 OR、词之间 AND"。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"miku", "zzz"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("multi-term search was not ANDed: %v", summaryIDs(res.Items))
	}

	// 关键词 + CJK 字面混用同样 AND。
	res = f.search(t, vis, domain.SearchSpec{PrefixTerms: []string{"miku"}, CJKLiterals: []string{"小狐"}, Limit: 10})
	if len(res.Items) != 0 {
		t.Fatalf("prefix+literal search was not ANDed: %v", summaryIDs(res.Items))
	}
}

// TestSearchSkipsConvergenceWhenNoGroupExists 钉住 fix round 6 的等价性：
// 库里**没有任何分组**时，默认（收敛）路径必须与 `Ungrouped=true` 逐字段一致——
// 此时每行自成一组，收敛是恒等映射，跳过它不改变任何结果。
//
// 这条断言同时守住"跳过"的实现方式：一旦有人把跳过做成"少查一列/少 join 组表"，
// groupKey/groupTitle/versionCount 会与逐版本路径分叉，这里立刻红。
func TestSearchSkipsConvergenceWhenNoGroupExists(t *testing.T) {
	f := newSearchFixture(t)
	ctx := context.Background()

	var groupedRows int
	if err := f.db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM models WHERE group_id IS NOT NULL`).Scan(&groupedRows); err != nil {
		t.Fatalf("count grouped rows: %v", err)
	}
	if groupedRows != 0 {
		t.Fatalf("fixture has %d grouped rows, want 0 (this case must run on an un-grouped db)", groupedRows)
	}

	vis := f.vis()
	converged := f.search(t, vis, domain.SearchSpec{Limit: 10})
	ungrouped := f.search(t, vis, domain.SearchSpec{Limit: 10, Ungrouped: true})

	if !reflect.DeepEqual(converged.Items, ungrouped.Items) {
		t.Fatalf("items differ between default and grouped=false on an un-grouped db:\n default = %+v\n grouped=false = %+v",
			converged.Items, ungrouped.Items)
	}
	if !reflect.DeepEqual(converged.Facets, ungrouped.Facets) {
		t.Fatalf("facets differ:\n default = %+v\n grouped=false = %+v", converged.Facets, ungrouped.Facets)
	}
	if converged.TotalEstimate != ungrouped.TotalEstimate {
		t.Fatalf("total = %d, want %d", converged.TotalEstimate, ungrouped.TotalEstimate)
	}
	// 每行就是它自己：versionCount 恒为 1，groupKey 仍是 "model:<id>"。
	for _, item := range converged.Items {
		if item.VersionCount != 1 {
			t.Fatalf("versionCount[%s] = %d, want 1 (identity convergence)", item.ID, item.VersionCount)
		}
		if item.GroupKey != "model:"+string(item.ID) {
			t.Fatalf("groupKey[%s] = %q, want model:<id>", item.ID, item.GroupKey)
		}
	}
	if len(converged.Items) == 0 {
		t.Fatal("fixture returned no items; the equivalence assertion would be vacuous")
	}
}

// TestSearchStillConvergesWhenGroupsExist 是探测的回归保护：库里有分组时仍必须收敛，
// 且分面/总数按组计（探测只影响"要不要收敛"，不改变口径）。
func TestSearchStillConvergesWhenGroupsExist(t *testing.T) {
	f := newVersionGroupFixture(t)

	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	if len(res.Items) != 1 {
		t.Fatalf("items = %v, want 1 collapsed row", summaryIDs(res.Items))
	}
	item := res.Items[0]
	if item.VersionLabel != "1.10" || item.VersionCount != 3 {
		t.Fatalf("representative = %s/%q count %d, want 1.10/3", item.ID, item.VersionLabel, item.VersionCount)
	}
	if got := facetCount(res.Facets.Custom, f.shared); got != 1 {
		t.Fatalf("shared tag facet = %d, want 1 (per group)", got)
	}
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1 (groups, not versions)", res.TotalEstimate)
	}

	// 同一个有组的库上，grouped=false 仍然逐版本返回（探测不吞掉显式开关）。
	if res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10, Ungrouped: true}); len(res.Items) != 3 {
		t.Fatalf("ungrouped items = %d, want 3", len(res.Items))
	}
}

// recordingQuerier 记录经过仓储的每条 SQL，供"探测只做一次""是否跳过收敛"这类
// **行为**断言使用（等价性断言无法区分"收敛"与"恒等收敛"）。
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
//   - 无组库：联想不收敛（探测 1 次 → 直接走逐版本可见集），不白付一次全量聚合；
//   - 有组库：联想收敛（一次分组聚合），与分面同一份派生表。
//
// 与 SQLite 侧同名用例同形：两个后端的联想必须用同一口径、同一份探测结论。
func TestSuggestSkipsCollapseWithoutGroups(t *testing.T) {
	const (
		probeMarker  = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker  = `GROUP BY v.gk`
		suggestShape = `tags t`
	)

	run := func(t *testing.T, db *DB, prefix string) *recordingQuerier {
		t.Helper()
		rec := &recordingQuerier{}
		if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			q, err := querierOf(tx)
			if err != nil {
				return err
			}
			rec.querier = q
			vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}
			_, err = (&modelRepo{q: rec}).SuggestVisible(ctx, vis, prefix, nil, 10)
			return err
		}); err != nil {
			t.Fatalf("SuggestVisible: %v", err)
		}
		return rec
	}

	t.Run("无组库：不收敛", func(t *testing.T) {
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
	})

	t.Run("有组库：收敛", func(t *testing.T) {
		f := newSuggestGroupFixture(t)
		rec := run(t, f.db, "mul")
		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1", got)
		}
		if got := rec.countMatching(groupMarker); got != 1 {
			t.Fatalf("collapsed suggest queries = %d, want 1 (按组计数)", got)
		}
	})
}

// TestSearchProbesGroupsOncePerRequest 是 fix round 6 的**行为**断言（等价性断言不够：
// 无组库上"收敛"与"恒等收敛"结果一样，只有 SQL 形状能区分）：
//   - 无组库 → 探测恰好 1 次，且列表/分面/总数三条查询都**不含**分组聚合（跳过收敛）；
//   - 有组库 → 探测仍恰好 1 次，且三条查询都含分组聚合（照旧收敛）。
func TestSearchProbesGroupsOncePerRequest(t *testing.T) {
	const (
		probeMarker = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker = `GROUP BY v.gk`
	)

	run := func(t *testing.T, db *DB, vis domain.VisibilityFilter) *recordingQuerier {
		t.Helper()

		rec := &recordingQuerier{}
		err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			q, err := querierOf(tx)
			if err != nil {
				return err
			}
			rec.querier = q
			repo := &modelRepo{q: rec}
			_, err = repo.SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
			return err
		})
		if err != nil {
			t.Fatalf("SearchVisible: %v", err)
		}
		return rec
	}

	t.Run("无组库：探测一次且跳过收敛", func(t *testing.T) {
		f := newSearchFixture(t) // 该 fixture 不写 group_id
		rec := run(t, f.db, f.vis())

		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1 per request", got)
		}
		if got := rec.countMatching(groupMarker); got != 0 {
			t.Fatalf("collapsed queries = %d, want 0 on an un-grouped db (收敛应当被跳过)", got)
		}
		if got := rec.countMatching(`1 AS version_count`); got != 3 {
			t.Fatalf("ungrouped-shaped queries = %d, want 3 (items + facets + count)", got)
		}
	})

	t.Run("有组库：探测一次且照旧收敛", func(t *testing.T) {
		f := newVersionGroupFixture(t)
		rec := run(t, f.db, f.vis())

		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1 per request", got)
		}
		// 列表与总数合并成一条（窗口列带 total）：收敛聚合是 items+facet=2，不再有独立的 count。
		if got := rec.countMatching(groupMarker); got != 2 {
			t.Fatalf("collapsed queries = %d, want 2 (items + facets)", got)
		}
		if got := rec.countMatching(`COUNT(*) OVER () AS total`); got != 1 {
			t.Fatalf("window-total queries = %d, want 1（列表与总数合并成一次扫描）", got)
		}
		if got := rec.countMatching(`SELECT COUNT(*) FROM (SELECT grp.rep_id`); got != 0 {
			t.Fatalf("separate total queries = %d, want 0（总数已由窗口带出）", got)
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
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		repo := &modelRepo{q: mtx.q}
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
			mtx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			var err error
			res, err = (&modelRepo{q: mtx.q}).SearchVisible(ctx, vis,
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

// TestSearchSkipFlagsIssueOnlyListQuery 用 **SQL 形状**钉住分面/总数缓存的读路径
// （设计稿 §10.5、§10.6 的验收项「命中时不发分面/计数查询」）。
//
// 为什么必须是形状断言：跳过与否**结果上分不出来**——缓存层会用快照把 Facets 与
// TotalEstimate 填回去，返回的 JSON 一模一样，只有"这条 SQL 到底发没发"能区分。
// 若把适配器里的 `if !spec.SkipFacets` 去掉（变异自检），本用例立刻红。
//
// 与 sqlite 版的差异（已知且写明的条数差异）：MariaDB 把"未筛选的分面"合并成
// **一条**聚合（facetGroups），所以基线里 facetMarker 是 1 而不是 5；"只跳总数"
// 子用例断言的也是 1。语义相同，形状按各自的实现断言。
func TestSearchSkipFlagsIssueOnlyListQuery(t *testing.T) {
	const (
		// 分面聚合的唯一特征（facetGroupCounts 的 ROW_NUMBER 截断）。
		facetMarker = `ROW_NUMBER() OVER (PARTITION BY t.type`
		// 合并路径的总数窗口列：SkipTotal 时连它都不许出现。
		windowMarker = `COUNT(*) OVER ()`
		// 独立计数查询（合并路径没有行时才会发）：SkipTotal 时一条都不许发。
		countMarker = `SELECT COUNT(*) FROM (`
		// 列表查询的唯一特征（只有 summary 形态的派生表才回表取 capabilities）。
		listMarker  = `COALESCE(pr.capabilities`
		probeMarker = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`

		// 未筛选分面在 MariaDB 上合并成一条（见 facets 的注释）。
		facetQueries = 1
	)

	type shape struct {
		facetMarker, windowMarker, countMarker, listMarker, probeMarker int
	}
	run := func(t *testing.T, extra func(*domain.SearchSpec)) (*domain.SearchResult, shape) {
		t.Helper()
		f := newSuggestGroupFixture(t)
		rec := &recordingQuerier{}
		var res *domain.SearchResult
		if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
			mtx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			rec.querier = mtx.q
			spec := domain.SearchSpec{Limit: 3}
			if extra != nil {
				extra(&spec)
			}
			var err error
			res, err = (&modelRepo{q: rec}).SearchVisible(ctx, f.vis(), spec)
			return err
		}); err != nil {
			t.Fatalf("SearchVisible: %v", err)
		}
		return res, shape{
			facetMarker:  rec.countMatching(facetMarker),
			windowMarker: rec.countMatching(windowMarker),
			countMarker:  rec.countMatching(countMarker),
			listMarker:   rec.countMatching(listMarker),
			probeMarker:  rec.countMatching(probeMarker),
		}
	}

	baseline, baseShape := run(t, nil)
	// 基线自检：先证明这些 label 确实指向"完整检索"，否则后面的 0 断言毫无意义。
	if baseShape.facetMarker != facetQueries || baseShape.windowMarker != 1 || baseShape.listMarker != 1 {
		t.Fatalf("基线形状 = %+v, want facets=%d window=1 list=1", baseShape, facetQueries)
	}
	if baseline.TotalEstimate <= 0 || len(baseline.Items) == 0 {
		t.Fatalf("基线结果为空（total=%d, items=%d）：用例需要非空数据集", baseline.TotalEstimate, len(baseline.Items))
	}

	t.Run("两个都跳过：只剩列表", func(t *testing.T) {
		res, got := run(t, func(s *domain.SearchSpec) {
			s.SkipFacets = true
			s.SkipTotal = true
		})
		if got.facetMarker != 0 {
			t.Fatalf("分面聚合发了 %d 条, want 0（SkipFacets 必须一条都不发）", got.facetMarker)
		}
		if got.windowMarker != 0 {
			t.Fatalf("窗口计数列出现 %d 次, want 0（SkipTotal 不许用 COUNT(*) OVER ()）", got.windowMarker)
		}
		if got.countMarker != 0 {
			t.Fatalf("独立计数查询发了 %d 条, want 0", got.countMarker)
		}
		if got.listMarker != 1 {
			t.Fatalf("列表查询 = %d 条, want 1（跳过计数不等于跳过列表）", got.listMarker)
		}
		if got.probeMarker != 1 {
			t.Fatalf("组探测 = %d 次, want 1（收敛模式与缓存开关无关）", got.probeMarker)
		}
		if res.TotalEstimate != 0 {
			t.Fatalf("TotalEstimate = %d, want 0（跳过计数就必须是零值，不能编一个）", res.TotalEstimate)
		}
		if len(res.Facets.Author)+len(res.Facets.Work)+len(res.Facets.Character)+
			len(res.Facets.Rating)+len(res.Facets.Custom) != 0 {
			t.Fatalf("Facets 非空：%+v", res.Facets)
		}
		if !reflect.DeepEqual(summaryIDs(res.Items), summaryIDs(baseline.Items)) {
			t.Fatalf("Items = %v, want %v（跳过计数/分面不得改变列表本身）",
				summaryIDs(res.Items), summaryIDs(baseline.Items))
		}
	})

	t.Run("只跳分面", func(t *testing.T) {
		res, got := run(t, func(s *domain.SearchSpec) { s.SkipFacets = true })
		if got.facetMarker != 0 {
			t.Fatalf("分面聚合发了 %d 条, want 0", got.facetMarker)
		}
		if got.windowMarker != 1 {
			t.Fatalf("窗口计数列出现 %d 次, want 1（只跳分面时总数仍要准确）", got.windowMarker)
		}
		if res.TotalEstimate != baseline.TotalEstimate {
			t.Fatalf("TotalEstimate = %d, want %d", res.TotalEstimate, baseline.TotalEstimate)
		}
	})

	t.Run("只跳总数", func(t *testing.T) {
		res, got := run(t, func(s *domain.SearchSpec) { s.SkipTotal = true })
		if got.facetMarker != facetQueries {
			t.Fatalf("分面聚合发了 %d 条, want %d（只跳总数时分面仍要完整）", got.facetMarker, facetQueries)
		}
		if got.windowMarker != 0 {
			t.Fatalf("窗口计数列出现 %d 次, want 0", got.windowMarker)
		}
		if got.countMarker != 0 {
			t.Fatalf("独立计数查询发了 %d 条, want 0", got.countMarker)
		}
		if res.TotalEstimate != 0 {
			t.Fatalf("TotalEstimate = %d, want 0", res.TotalEstimate)
		}
		if !reflect.DeepEqual(res.Facets, baseline.Facets) {
			t.Fatalf("Facets 与基线不一致：跳过总数不得影响分面")
		}
	})
}
