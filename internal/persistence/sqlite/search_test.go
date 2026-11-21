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
		// 默认模式的派生表条数：列表 1 + 分面 5 + 总数 1。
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
		if got := rec.countMatching(groupMarker); got != wantShapedQueries {
			t.Fatalf("collapsed queries = %d, want %d (items + facets(5) + count)",
				got, wantShapedQueries)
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
