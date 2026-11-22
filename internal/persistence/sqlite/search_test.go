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
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		var err error
		out, err = (&modelRepo{q: sqltx.q}).suggestVisible(ctx, f.vis(), prefix, nil, 10, grouped)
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
//   - 无组库：联想不收敛（探测 1 次 → 直接走逐版本可见集），不白付一次全量聚合；
//   - 有组库：联想收敛（一次分组聚合），与分面同一份派生表。
//
// 为什么值得一条用例：这条探测是联想的**唯一**性能裁决（T11 的结论：无组时收敛是
// 恒等变换但代价不是），退回去只会表现为"某个库上联想慢"，用例看不出症状。
func TestSuggestSkipsCollapseWithoutGroups(t *testing.T) {
	const (
		probeMarker  = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker  = `GROUP BY v.gk`
		suggestShape = `tags t`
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

// TestSearchProbesGroupsOncePerRequest 是**行为**断言（等价性断言不够：无组库上
// "收敛"与"恒等收敛"结果一样，只有 SQL 形状能区分）：
//
//   - 无组库 + 默认模式 → 探测恰好 1 次，且三条（这里是 1+5+1=7 条）派生表都**不含**
//     分组聚合（收敛被跳过）；已是逐版本形状；
//   - 有组库 + 默认模式 → 探测仍恰好 1 次，且三条路径都含分组聚合（照旧收敛）；
//   - `Ungrouped=true` → **不探测**（与 MariaDB 同形：这条旧快路径不需要知道库里有组）。
//
// 为什么条数与 MariaDB 不同：SQLite 的分面是"每个类型一条查询"（5 条，
// 见 facetCounts 的注释），MariaDB 把未筛选的分面合并成一条，所以那边是 3 条。
// 这里断言的是"同样的 SQL 形状出现了几次"，条数差异是已知且写明的。
func TestSearchProbesGroupsOncePerRequest(t *testing.T) {
	const (
		probeMarker    = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`
		groupMarker    = `GROUP BY v.gk`
		ungroupedShape = `1 AS version_count`
		// 默认模式的派生表条数：列表 1（含总数窗口）+ 分面 5。
		wantShapedQueries = 7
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
		if got := rec.countMatching(ungroupedShape); got != wantShapedQueries {
			t.Fatalf("ungrouped-shaped queries = %d, want %d (items + facets(5) + count)",
				got, wantShapedQueries)
		}
	})

	t.Run("有组库：探测一次且照旧收敛", func(t *testing.T) {
		f := newVersionGroupFixture(t)
		rec := run(t, f.db, f.vis(), domain.SearchSpec{Limit: 10})

		if got := rec.countMatching(probeMarker); got != 1 {
			t.Fatalf("group probe ran %d times, want exactly 1 per request", got)
		}
		// 列表与总数合并成一条（窗口列带 total）：收敛聚合是 items+facet，不再有独立的 count。
		if got := rec.countMatching(groupMarker); got != wantShapedQueries-1 {
			t.Fatalf("collapsed queries = %d, want %d (items + facets)", got, wantShapedQueries-1)
		}
		// 合并的证据：列表查询带窗口列，且本请求不再有独立的 COUNT(*) 总数查询。
		if got := rec.countMatching(`COUNT(*) OVER () AS total`); got != 1 {
			t.Fatalf("window-total queries = %d, want 1（列表与总数合并成一次扫描）", got)
		}
		if got := rec.countMatching(`SELECT COUNT(*) FROM (SELECT grp.rep_id`); got != 0 {
			t.Fatalf("separate total queries = %d, want 0（总数已由窗口带出）", got)
		}
		if got := rec.countMatching(ungroupedShape); got != 0 {
			t.Fatalf("ungrouped-shaped queries = %d, want 0 on a grouped db", got)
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

// TestSearchSkipFlagsIssueOnlyListQuery 用 **SQL 形状**钉住分面/总数缓存的读路径
// （设计稿 §10.5、§10.6 的验收项「命中时不发分面/计数查询」）。
//
// 为什么必须是形状断言：跳过与否**结果上分不出来**——缓存层会用快照把 Facets 与
// TotalEstimate 填回去，返回的 JSON 一模一样，只有"这条 SQL 到底发没发"能区分。
// 若把适配器里的 `if !spec.SkipFacets` 去掉（变异自检），本用例立刻红。
//
// 四个子用例覆盖"两个标志各自独立生效"：只跳分面时总数仍必须准确，只跳总数时
// 分面仍必须完整——把两个标志合成一个布尔会让其中一半静默失效。
func TestSearchSkipFlagsIssueOnlyListQuery(t *testing.T) {
	const (
		// sqlite 的分面是「每个类型一条查询」，每条都带这个聚合（见 facetCounts）。
		facetMarker = `COUNT(DISTINCT mt.model_id)`
		// 合并路径的总数窗口列：SkipTotal 时连它都不许出现。
		windowMarker = `COUNT(*) OVER ()`
		// 独立计数查询（合并路径没有行时才会发）：SkipTotal 时一条都不许发。
		countMarker = `SELECT COUNT(*) FROM (`
		// 列表查询的唯一特征（只有 summary 形态的派生表才回表取 capabilities）。
		listMarker = `COALESCE(pr.capabilities`
		// 组探测：与三个标志无关，仍在每次请求里各做一次。
		probeMarker = `EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`

		// facetTypes 是 domain.FacetTypes 的条数（sqlite 每类型一条分面查询）。
		facetTypes = 5
	)

	type shape struct {
		facetMarker, windowMarker, countMarker, listMarker, probeMarker int
	}
	run := func(t *testing.T, extra func(*domain.SearchSpec)) (*domain.SearchResult, shape) {
		t.Helper()
		f := newSuggestGroupFixture(t)
		rec := &recordingQuerier{}
		var res *domain.SearchResult
		if err := f.db.WithTx(context.Background(), func(ctx context.Context, atx app.Tx) error {
			sqltx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			rec.querier = sqltx.q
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
	// 基线自检：先证明这组 label 确实指向"完整检索"，否则后面的 0 断言毫无意义
	// （一个永远为 0 的 marker 会让"跳过"用例假绿）。
	if baseShape.facetMarker != facetTypes || baseShape.windowMarker != 1 || baseShape.listMarker != 1 {
		t.Fatalf("基线形状 = %+v, want facets=%d window=1 list=1", baseShape, facetTypes)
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
			t.Fatalf("分面查询发了 %d 条, want 0（SkipFacets 必须一条都不发）", got.facetMarker)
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
		// SkipTotal 时 rows.Next() 扫出来的行里没有 total 列，落到零值即可：
		// 命中路径由缓存层回填（见 app/searchcache.go），适配器不假装知道。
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
			t.Fatalf("分面查询发了 %d 条, want 0", got.facetMarker)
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
		if got.facetMarker != facetTypes {
			t.Fatalf("分面查询发了 %d 条, want %d（只跳总数时五类分面仍要完整）", got.facetMarker, facetTypes)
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
