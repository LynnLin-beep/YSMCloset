package mariadb

import (
	"context"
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
	// 大小写不同但归一等价的前缀仍然命中（sqlite 版用 strings.ToLower，ASCII 结果相同）。
	if got := suggest(f.vis(), "X", []domain.TagType{domain.TagAuthor}); len(got) != 1 {
		t.Fatalf("uppercase prefix did not match: %+v", got)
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
