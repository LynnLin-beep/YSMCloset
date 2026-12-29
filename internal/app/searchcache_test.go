package app

// 本文件覆盖「分面 + 总数」缓存（设计稿 §10）：键的每个维度、TTL、LRU、单飞、
// 开关，以及最要紧的两条不变量——
//
//   - 命中路径**不发**分面/计数查询（用 spec.SkipFacets/SkipTotal 断言，适配器侧另有
//     SQL 形状用例）；
//   - **Items 永不来自缓存**（"两次请求返回不同内容"的用例专门钉住它）。
//
// 变异自检（本文件的价值所在）：
//   - 命中时仍整查（不置跳过标志）→ TestSearchCacheHitSkipsAggregates 红；
//   - 命中时把 Items 也存起来/复用 → TestSearchCacheNeverCachesItems 红。

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

// mutableClock 是可推进的时钟：TTL 用例不能真的 sleep 30 s。
type mutableClock struct {
	mu  sync.Mutex
	now time.Time
}

func newMutableClock() *mutableClock { return &mutableClock{now: fixedNow} }

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// mustSpec 用**真实解析器**产出 SearchSpec。
//
// 为什么不用手搓的 spec：缓存键里的"归一关键词"维度就是解析产物
// （PrefixTerms / CJKLiterals 已 NFKC + casefold），只有走真解析器才能证明
// "ＭＩＫＵ" 与 "miku" 共用一个键。
func mustSpec(t *testing.T, raw string, f domain.Filters) domain.SearchSpec {
	t.Helper()
	spec, err := search.NewParser().Parse(raw, f, 20)
	if err != nil {
		t.Fatalf("Parse(%q): %v", raw, err)
	}
	return spec
}

// baseVis / baseSpec 是键维度用例的共同起点。
func baseVis() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "usr-1",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"g-2", "g-1"},
		PolicyEpoch:  7,
		CatalogEpoch: 11,
	}
}

func baseSpec(t *testing.T) domain.SearchSpec {
	t.Helper()
	return mustSpec(t, "Miku 初音", domain.Filters{
		Author: []domain.TagID{"tag-b", "tag-a"},
		Work:   []domain.TagID{"tag-w"},
	})
}

// TestSearchCacheKeyDimensions 逐维验证缓存键（设计稿 §10.2）。
//
// 每个维度都必须有"变则 miss"与"不变则共享"两个方向：只测前者会让缓存退化成
// "几乎不命中"（每个用户、每次翻页各一份）；只测后者会让不同可见集串味（安全问题）。
func TestSearchCacheKeyDimensions(t *testing.T) {
	baseKey := searchCacheKeyFor(baseVis(), baseSpec(t))

	cases := []struct {
		name     string
		mutate   func(*domain.VisibilityFilter, *domain.SearchSpec, *testing.T)
		wantSame bool
	}{
		{"组集合顺序无关", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.GroupIDs = []domain.GroupID{"g-1", "g-2"}
		}, true},
		{"userID 不影响（可见性只看组）", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.UserID = "usr-2"
		}, true},
		{"Role 不影响（visibleClause 不看角色）", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.Role = domain.RoleAdmin
		}, true},
		{"组集合变化 → 新键", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.GroupIDs = []domain.GroupID{"g-1", "g-2", "g-3"}
		}, false},
		{"policyEpoch 变化 → 新键", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.PolicyEpoch++
		}, false},
		{"catalogEpoch 变化 → 新键", func(v *domain.VisibilityFilter, _ *domain.SearchSpec, _ *testing.T) {
			v.CatalogEpoch++
		}, false},
		{"收敛模式变化 → 新键", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, _ *testing.T) {
			s.Ungrouped = true
		}, false},
		{"关键词大小写/全角归一后相同", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, t *testing.T) {
			*s = mustSpec(t, "ＭＩＫＵ 初音", baseSpec(t).Filters)
		}, true},
		{"关键词不同 → 新键", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, t *testing.T) {
			*s = mustSpec(t, "miku kon", domain.Filters{})
		}, false},
		{"筛选顺序无关（类型内是 OR）", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, _ *testing.T) {
			s.Filters.Author = []domain.TagID{"tag-a", "tag-b"}
		}, true},
		{"筛选项变化 → 新键", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, _ *testing.T) {
			s.Filters.Work = nil
		}, false},
		{"limit / 游标不进键（翻页共用）", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, _ *testing.T) {
			s.Limit = 3
			s.After = &domain.CursorPosition{UpdatedAtMicro: 1, ModelID: "mdl-x"}
		}, true},
		{"跳过标志不进键（它们是读路径产物）", func(_ *domain.VisibilityFilter, s *domain.SearchSpec, _ *testing.T) {
			s.SkipFacets = true
			s.SkipTotal = true
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vis, spec := baseVis(), baseSpec(t)
			tc.mutate(&vis, &spec, t)
			got := searchCacheKeyFor(vis, spec)
			if same := got == baseKey; same != tc.wantSame {
				t.Fatalf("键相同 = %v, want %v（维度：%s）", same, tc.wantSame, tc.name)
			}
		})
	}
}

// TestSearchCacheLookupStateThreeStates 钉住 §12.1 的三态判定（缓存层，不经用例层）：
//
//	fresh  : age ≤ TTL
//	stale  : TTL < age ≤ TTL×StaleMaxFactor（同键、可用来出页，但要顺手后台重建）
//	miss   : 无条目，或超过陈旧上限（条目**当场删除**，让下一次请求同步重建）
//
// 边界取值与设计稿一致（§12.1 写的是 ≤）：age 恰为 TTL 仍是 fresh，恰为 TTL×上限仍是 stale。
// 变异自检：把 stale 并进 miss（像 SWR 之前那样）→ 本用例的 cacheStale 断言红。
func TestSearchCacheLookupStateThreeStates(t *testing.T) {
	cfg := DefaultConfig() // 默认 TTL = 30 s、StaleMaxFactor = 5
	c := newSearchCache(cfg)
	key := searchCacheKey{1}
	start := fixedNow
	c.store(key, facetSnapshot{total: 3, storedAt: start})

	ttl := cfg.CacheTTL
	staleMax := ttl * time.Duration(cfg.StaleMaxFactor)

	if snap, st := c.lookupState(key, start.Add(ttl)); st != cacheFresh || snap.total != 3 {
		t.Fatalf("age == TTL: state=%v total=%d, want fresh/3（设计稿写的是 age ≤ TTL）", st, snap.total)
	}
	if _, st := c.lookupState(key, start.Add(ttl+time.Second)); st != cacheStale {
		t.Fatalf("age = TTL+1s: state=%v, want stale（SWR 的服务区间）", st)
	}
	if _, st := c.lookupState(key, start.Add(staleMax)); st != cacheStale {
		t.Fatalf("age == TTL×上限: state=%v, want stale（边界仍可服务）", st)
	}
	// 超过陈旧上限：过期，且条目当场删除（留着只占容量、还会让后续请求反复走判定）。
	if _, st := c.lookupState(key, start.Add(staleMax+time.Second)); st != cacheMiss {
		t.Fatalf("age > TTL×上限: state=%v, want miss（超过上限必须同步重建）", st)
	}
	c.mu.Lock()
	_, still := c.entries[key]
	c.mu.Unlock()
	if still {
		t.Fatalf("超过陈旧上限的条目没有被删除")
	}

	// 时钟回拨（NTP 校正）按 fresh 处理：把它当过期会让整批缓存瞬间失效，
	// 而偏旧的上界仍由下一次真正超时的判定兜住（与 SWR 之前的取舍相同）。
	c.store(key, facetSnapshot{total: 3, storedAt: start})
	if _, st := c.lookupState(key, start.Add(-time.Hour)); st != cacheFresh {
		t.Fatalf("时钟回拨: state=%v, want fresh", st)
	}

	// stale 也是"服务了一次"：计入 hits（fresh 与 stale 的区分在 App 层 staleServed）。
	hits, misses, _, _ := c.stats()
	if hits != 4 || misses != 1 {
		t.Fatalf("hits/misses = %d/%d, want 4/1（4 次服务 + 1 次超上限）", hits, misses)
	}
}

// TestSearchCacheLRUEviction 钉住容量淘汰：LRU 顺序 + 淘汰计数。
func TestSearchCacheLRUEviction(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheSize = 2
	c := newSearchCache(cfg)

	k1 := searchCacheKey{1}
	k2 := searchCacheKey{2}
	k3 := searchCacheKey{3}
	for _, k := range []searchCacheKey{k1, k2} {
		c.store(k, facetSnapshot{total: 1, storedAt: fixedNow})
	}
	// 摸一下 k1，让它变成"最近使用"。
	if _, st := c.lookupState(k1, fixedNow); st != cacheFresh {
		t.Fatalf("k1 应命中: state=%v", st)
	}
	c.store(k3, facetSnapshot{total: 1, storedAt: fixedNow})

	if _, st := c.lookupState(k1, fixedNow); st != cacheFresh {
		t.Fatalf("k1 被淘汰：LRU 应淘汰最久未用的 k2（state=%v）", st)
	}
	if _, st := c.lookupState(k2, fixedNow); st != cacheMiss {
		t.Fatalf("k2 仍在缓存：容量 2 已写入第三个键（state=%v）", st)
	}
	if _, _, evictions, _ := c.stats(); evictions != 1 {
		t.Fatalf("evictions = %d, want 1", evictions)
	}
}

// TestSearchCacheBytesBudget 钉住字节预算：超预算淘汰，单条超预算不缓存。
func TestSearchCacheBytesBudget(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheMaxBytes = 2048
	c := newSearchCache(cfg)

	// 单条超预算：不缓存（也不能把整张表挤空）。
	huge := domain.Facets{Custom: make([]domain.FacetCount, 100)}
	for i := range huge.Custom {
		huge.Custom[i] = domain.FacetCount{TagID: "tag-xxxxxxxxxxxxxxxx", Name: "一个很长很长的标签名字-xxxxxxxxxxxx"}
	}
	if snapshotBytes(huge) <= cfg.CacheMaxBytes {
		t.Fatalf("用例假设失败：构造的快照没有超过预算（%d <= %d）", snapshotBytes(huge), cfg.CacheMaxBytes)
	}
	c.store(searchCacheKey{9}, facetSnapshot{facets: huge, storedAt: fixedNow})
	if _, st := c.lookupState(searchCacheKey{9}, fixedNow); st != cacheMiss {
		t.Fatalf("单条超预算的快照被缓存了（state=%v）", st)
	}
	if _, _, _, bytes := c.stats(); bytes != 0 {
		t.Fatalf("bytes = %d, want 0（超预算的快照不占账）", bytes)
	}

	// 多份小快照累计超预算：总占用必须收敛到预算内。
	small := domain.Facets{Author: []domain.FacetCount{{TagID: "tag-a", Name: "A"}}}
	for i := 0; i < 20; i++ {
		c.store(searchCacheKey{byte(i)}, facetSnapshot{facets: small, storedAt: fixedNow})
	}
	if _, _, _, bytes := c.stats(); bytes > cfg.CacheMaxBytes {
		t.Fatalf("bytes = %d > 预算 %d", bytes, cfg.CacheMaxBytes)
	}
	if _, _, evictions, _ := c.stats(); evictions == 0 {
		t.Fatalf("evictions = 0：写了 20 份小快照，预算 2 KiB 不可能全装下")
	}
}

// ---------------------------------------------------------------------------
// 代表 id 快照（设计稿 §11）
// ---------------------------------------------------------------------------

// seedSnapshotLibrary 造一个"两组 + 未分组"的小数据集（§11 的 25k 组规模的缩影）：
//
//	组 A：a-1.0 / a-1.9 / a-1.10（代表 = a-1.10，可见版本数 3）
//	组 B：b-1.0 / b-2.0（代表 = b-2.0，可见版本数 2）
//	未分组：solo（版本数 1）
//
// updated_at 按 stamp 递增 ⇒ 代表版本序 = solo, b-2.0, a-1.10（与适配器同一条排序）。
// 版本号用数值排序键（1.9 < 1.10）：代表版本取"版本号最大"而不是"最近更新"。
//
// 标签（§13 之后分面按标签算，所以这份数据也必须带标签）：
//   - 代表版本：a-1.10 / b-2.0 / solo 各带 author "Hatsune Miku" ⇒ 分面 author=3；
//   - **只挂在非代表版本上**的 custom "OldOnly"（a-1.0/a-1.9）：分面必须是 0（不出现），
//     这正是 §4.6 记录在案的"数代表版本"口径，也是 §13 单遍聚合最容易被写错的地方。
func seedSnapshotLibrary(t *testing.T, ta *testApp) {
	t.Helper()
	tagMiku := domain.Tag{ID: "tag-author-miku", Type: domain.TagAuthor, Name: "Hatsune Miku", Canonical: "hatsune miku"}
	tagVocaloid := domain.Tag{ID: "tag-custom-vocaloid", Type: domain.TagCustom, Name: "Vocaloid", Canonical: "vocaloid"}
	tagOldOnly := domain.Tag{ID: "tag-custom-oldonly", Type: domain.TagCustom, Name: "OldOnly", Canonical: "oldonly"}
	rows := []struct {
		id    domain.ModelID
		name  string
		group domain.ModelGroupID
		sort  int64
		stamp int
		tags  []domain.Tag
	}{
		{"a-1.0", "A 1.0", "grp-a", 1_000_000, 0, []domain.Tag{tagMiku, tagOldOnly}},
		{"a-1.9", "A 1.9", "grp-a", 1_900_000, 1, []domain.Tag{tagMiku, tagOldOnly}},
		{"a-1.10", "A 1.10", "grp-a", 10_100_000, 2, []domain.Tag{tagMiku}},
		{"b-1.0", "B 1.0", "grp-b", 1_000_000, 3, []domain.Tag{tagVocaloid}},
		{"b-2.0", "B 2.0", "grp-b", 2_000_000, 4, []domain.Tag{tagMiku, tagVocaloid}},
		{"solo", "Solo", "", 0, 5, []domain.Tag{tagMiku}},
	}
	for _, r := range rows {
		ta.models.add(&fakeModel{
			id: r.id, displayName: r.name, state: domain.ModelPublished,
			groupID: r.group, versionSort: r.sort, rowVersion: 1,
			updatedAt: fixedNow.Add(time.Duration(r.stamp) * time.Minute),
			tags:      r.tags,
		})
	}
	ta.models.setComputeSearch()
}

// newSnapshotApps 返回两个**数据完全相同**的实例：一个开着缓存（§10+§11），
// 一个关掉缓存（纯回源路径）。
//
// 对照的意义：设计稿 §11.5 要求"命中路径与回源路径逐字段相等"。拿同一份数据、
// 同一个请求分别打两个实例，等价性就有了权威口径——而不是"两次请求自己和自己比"。
func newSnapshotApps(t *testing.T) (cached, plain *testApp) {
	t.Helper()
	cached = newTestApp(t)
	seedSnapshotLibrary(t, cached)

	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	plain = newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, plain)
	return cached, plain
}

// pastEndCursor 构造一个"越过末页"的游标：位置是最后一行，于是续页从 len 开始（空页）。
//
// 手工签一个而不是"翻到底再取 NextCursor"：末页本来就不发游标，而越界行为恰恰要
// 在那一页之后才能测（§11.5 "游标越界 → 与未命中路径相同行为"）。
func pastEndCursor(t *testing.T, ta *testApp, last domain.ModelSummary, offset int) string {
	t.Helper()
	hash := cursorModeHash(ta.planner.FilterHash(domain.Filters{}, ""), false)
	return ta.planner.Encode(domain.CursorPosition{
		UpdatedAtMicro: last.UpdatedAt.UTC().UnixMicro(),
		ModelID:        last.ID,
		FilterHash:     hash,
		UserID:         string(userRegular.UserID),
		PolicyEpoch:    7, // fakeSettings 的默认代次（见 newFakeStore）
		CatalogEpoch:   11,
		Offset:         offset,
	})
}

// TestSearchCacheHitSkipsAggregates 是缓存的核心行为断言（§10 + §11）：
//
//	第一次（未命中）→ 建快照 + 算一次分面 + 回表出页（**不整查**，§11.2 的 miss 路径）；
//	第二次同一请求 → **只回表**：分面/总数/顺序全部来自两份缓存。
//
// 与 §10 阶段的差别：列表那一遍在命中时已经不扫可见集；round18 之后连**未命中**也不再
// "整查 + 额外建快照"（那会把收敛/排序付两遍，50k 上 miss 838 ms 的主因）。
//
// 变异自检：把 miss 路径改回"整查 + 额外建快照"→ 下面的 searchCallCount==0 断言立刻红。
func TestSearchCacheHitSkipsAggregates(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	first, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	// 未命中路径 = 快照(1) + **单遍取标签**(1) + 回表(1)，**零次整查、零条分面 SQL**（§13）。
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（miss 也走快照出页，不重复收敛/排序）", got)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1", got)
	}
	if got := cached.models.facetCountsCallCount(); got != 1 {
		t.Fatalf("单遍聚合查询次数 = %d, want 1（无分面筛选 → 单遍重建，§13.1）", got)
	}
	if got := cached.models.facetsCallCount(); got != 0 {
		t.Fatalf("分面 SQL 次数 = %d, want 0（无筛选时不许再发 FacetsVisible）", got)
	}
	if got := cached.models.byIDsCallCount(); got != 1 {
		t.Fatalf("ByIDs 次数 = %d, want 1（未命中路径也要回表取整行）", got)
	}
	if first.TotalEstimate != 3 || len(first.Items) != 3 {
		t.Fatalf("第一次结果不完整: total=%d items=%d", first.TotalEstimate, len(first.Items))
	}
	if len(first.Facets.Author) == 0 {
		t.Fatalf("未命中路径没有把分面带出来: %+v", first.Facets)
	}

	second, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（命中路径不许整查）", got)
	}
	if got := cached.models.byIDsCallCount(); got != 2 {
		t.Fatalf("ByIDs 次数 = %d, want 2（miss 一次 + 命中一次）", got)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（命中不许重建快照）", got)
	}
	if got := cached.models.facetsCallCount(); got != 0 {
		t.Fatalf("分面 SQL 次数 = %d, want 0（命中不许再算分面）", got)
	}
	if got := cached.models.facetCountsCallCount(); got != 1 {
		t.Fatalf("单遍聚合查询次数 = %d, want 1（命中不许重建：单遍那次是 miss 时唯一的）", got)
	}

	// 逐字段等价：以"关掉缓存的同一份数据"为权威口径。
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	for _, got := range []*SearchResult{first, second} {
		if !reflect.DeepEqual(got.Items, want.Items) {
			t.Fatalf("Items = %+v\nwant %+v（命中/回源必须逐字段相等）", got.Items, want.Items)
		}
		if got.TotalEstimate != want.TotalEstimate {
			t.Fatalf("TotalEstimate = %d, want %d", got.TotalEstimate, want.TotalEstimate)
		}
		if !reflect.DeepEqual(got.Facets, want.Facets) {
			t.Fatalf("Facets = %+v\nwant %+v（分面口径必须一致）", got.Facets, want.Facets)
		}
		if want.Items[0].VersionCount == 0 {
			t.Fatalf("用例假设失败：VersionCount 没算出来（假件的 computeSearch 没生效）")
		}
	}

	hits, misses, evictions, bytes := cached.CacheStats()
	if hits != 1 || misses != 1 {
		t.Fatalf("hits/misses = %d/%d, want 1/1", hits, misses)
	}
	if evictions != 0 {
		t.Fatalf("evictions = %d, want 0", evictions)
	}
	if bytes <= 0 {
		t.Fatalf("bytes = %d, want > 0（回填后应有占用）", bytes)
	}
}

// TestSearchCacheNeverCachesItems 是**安全不变量**用例（§10.1、§11.1）：
// 快照里只有 id/计数，行永远来自当次事务内的 ByIDs——所以数据一变，命中路径立刻看见。
//
// 怎么让它有牙：构建快照后**不 bump 代次**改一个字段，再请求同一页。若实现把行
// （或整份 Items）缓存起来，第二次会拿到旧名字 → 红。
func TestSearchCacheNeverCachesItems(t *testing.T) {
	cached, _ := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	first, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	if got := itemByID(first.Items, "solo"); got == nil || got.DisplayName != "Solo" {
		t.Fatalf("第一次的 solo = %+v, want DisplayName=Solo", got)
	}

	// 改数据但**不**动代次（模拟"漏 bump"）：只有"行实时取"才能看见。
	cached.models.byID["solo"].displayName = "Solo Renamed"

	second, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	got := itemByID(second.Items, "solo")
	if got == nil {
		t.Fatalf("命中路径丢了 solo: %+v", second.Items)
	}
	if got.DisplayName != "Solo Renamed" {
		t.Fatalf("命中路径拿到旧名字 %q：行被缓存了（§11.1 只允许缓存 id 与计数）", got.DisplayName)
	}
	// 总数来自快照（结构没变，所以仍是 3）——这正是不变量允许的"偏旧"范围。
	if second.TotalEstimate != 3 {
		t.Fatalf("TotalEstimate = %d, want 3（来自快照）", second.TotalEstimate)
	}
}

// itemByID 在 Items 里按 id 找一行（找不到返回 nil）。
func itemByID(items []domain.ModelSummary, id domain.ModelID) *domain.ModelSummary {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

// TestSearchCacheTTLExpiryThroughApp 从用例层验证时间维度的两条边界：
//
//	TTL 之内（age = TTL/2）→ 命中，不重建；
//	超过**陈旧上限**（age > TTL×StaleMaxFactor）→ 同步重建。
//
// TTL 与陈旧上限之间的那一段是 SWR 的服务区间（先返回旧快照 + 后台重建），
// 单独由 TestSearchCacheSWRServesStaleAndRefreshesInBackground 覆盖；
// 这里特意跳到上限之外，钉住"SWR 的兜底下界仍与 SWR 之前的 TTL 语义一致"（§12.1）。
func TestSearchCacheTTLExpiryThroughApp(t *testing.T) {
	cfg := DefaultConfig()
	clock := newMutableClock()
	cached := newTestAppDeps(t, clock, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, cached)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	clock.advance(cfg.CacheTTL / 2)
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（TTL 未到期应命中）", got)
	}
	if got := cached.models.byIDsCallCount(); got != 2 {
		t.Fatalf("ByIDs 次数 = %d, want 2（miss 一次 + 命中一次）", got)
	}

	clock.advance(cfg.CacheTTL*time.Duration(cfg.StaleMaxFactor) + time.Second)
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	// 同步：Search 返回时重建已经完成（不需要等后台），这正是"超过上限"的判据。
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（超过陈旧上限必须同步重建）", got)
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（重建快照即可，不必整查）", got)
	}
	if s, r, _ := cached.CacheSWRStats(); s != 0 || r != 0 {
		t.Fatalf("超过陈旧上限仍走了 SWR: staleServed=%d refreshes=%d, want 0/0", s, r)
	}
}

// TestSearchCacheEpochBumpMisses 钉住"代次进键"：目录/策略代次一变，旧快照不再被用。
func TestSearchCacheEpochBumpMisses(t *testing.T) {
	cached, _ := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	// 标签/组/发布变化 → catalogEpoch++
	if err := cached.settings.BumpCatalog(ctx, fixedNow); err != nil {
		t.Fatalf("BumpCatalog: %v", err)
	}
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（catalogEpoch 变化后必须重建）", got)
	}

	// 策略/成员变化 → policyEpoch++
	if err := cached.settings.BumpPolicy(ctx, fixedNow); err != nil {
		t.Fatalf("BumpPolicy: %v", err)
	}
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	if got := cached.models.repCallCount(); got != 3 {
		t.Fatalf("快照构建次数 = %d, want 3（policyEpoch 变化后必须重建）", got)
	}
}

// TestSearchCacheSharesAcrossUsersOfSameGroups 钉住"可见性签名不含 userID"：
// 同组用户共用一份快照（否则命中率被用户数整除）。
func TestSearchCacheSharesAcrossUsersOfSameGroups(t *testing.T) {
	cached, _ := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	u1 := domain.Principal{UserID: "usr-1", Username: "u1", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-1"}}
	u2 := domain.Principal{UserID: "usr-2", Username: "u2", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-1"}}
	u3 := domain.Principal{UserID: "usr-3", Username: "u3", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-2"}}

	for _, p := range []domain.Principal{u1, u2, u3} {
		if _, err := cached.Search(ctx, p, req); err != nil {
			t.Fatalf("Search(%s): %v", p.UserID, err)
		}
	}
	// u1 建快照；u2 同组 → 按快照回表；u3 换组 → 新键、再建一份。
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（未命中走快照出页）", got)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（同组只建一次）", got)
	}
	if got := cached.models.byIDsCallCount(); got != 3 {
		t.Fatalf("ByIDs 次数 = %d, want 3（两次 miss 各取本页 + 一次命中取本页）", got)
	}
}

// TestSearchCacheDisabledAlwaysQueries 钉住开关：关掉缓存时每次请求都整查，
// 且统计保持全零（没有缓存对象，不该假装有 miss 在发生）。
func TestSearchCacheDisabledAlwaysQueries(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	ta := newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, ta)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	for i := 0; i < 3; i++ {
		if _, err := ta.Search(ctx, userRegular, req); err != nil {
			t.Fatalf("Search#%d: %v", i+1, err)
		}
	}
	if got := ta.models.searchCallCount(); got != 3 {
		t.Fatalf("回源次数 = %d, want 3（缓存关闭时每次都整查）", got)
	}
	if got := ta.models.repCallCount(); got != 0 {
		t.Fatalf("快照构建次数 = %d, want 0（缓存关闭时不存在快照）", got)
	}
	for i := 0; i < 3; i++ {
		if spec, ok := ta.models.searchSpecAt(i); !ok || spec.SkipFacets || spec.SkipTotal {
			t.Fatalf("第 %d 次调用带了跳过标志（缓存关闭时不该有命中路径）: %+v", i, spec)
		}
	}
	if hits, misses, evictions, bytes := ta.CacheStats(); hits != 0 || misses != 0 || evictions != 0 || bytes != 0 {
		t.Fatalf("CacheStats = %d/%d/%d/%d, want 全零（缓存被关闭）", hits, misses, evictions, bytes)
	}
}

// TestSearchCacheSingleflight 钉住单飞（§10.5）在快照路径上仍然成立：
// 10 个并发同键首请求只**构建一次**快照（§11 验收项"同一键 10 并发只回源 1 次"）。
//
// 断言的四项缺一不可：整查 1 次、快照构建 1 次、其余 9 个各按快照回表一次、
// 所有结果逐字段相同。没有单飞的话 10 个请求会各建一份快照 → repCalls = 10。
func TestSearchCacheSingleflight(t *testing.T) {
	ta := newTestApp(t)
	seedSnapshotLibrary(t, ta)

	var (
		leaderIn = make(chan struct{})
		release  = make(chan struct{})
		once     sync.Once
	)
	ta.models.setRepHook(func() {
		// 领头者一进快照构建就卡住，等其余请求都走到等待点。
		once.Do(func() { close(leaderIn) })
		<-release
	})

	const n = 10
	results := make([]*SearchResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = ta.Search(context.Background(), userRegular,
				SearchRequest{Limit: 10})
		}(i)
	}

	<-leaderIn
	// 领头者已卡在快照构建里：给其余 9 个请求时间走到等待点（解析 + 可见集解析都是纯内存）。
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := ta.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（miss 也走快照出页）", got)
	}
	if got := ta.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（单飞失效：%d 个并发请求各建了一份）", got, n)
	}
	if got := ta.models.facetCountsCallCount(); got != 1 {
		t.Fatalf("单遍聚合查询次数 = %d, want 1（同键首批并发只构建一次，§13 单遍）", got)
	}
	if got := ta.models.facetsCallCount(); got != 0 {
		t.Fatalf("分面 SQL 次数 = %d, want 0（无筛选 → 单遍）", got)
	}
	if got := ta.models.byIDsCallCount(); got != n {
		t.Fatalf("ByIDs 次数 = %d, want %d（领头者 + 每个等待者各回表一次）", got, n)
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("第 %d 个请求失败: %v", i, errs[i])
		}
		if results[i].TotalEstimate != 3 {
			t.Fatalf("第 %d 个请求 TotalEstimate = %d, want 3（共享同一次回源）",
				i, results[i].TotalEstimate)
		}
		if !reflect.DeepEqual(results[i].Items, results[0].Items) {
			t.Fatalf("第 %d 个请求的 Items 与第 0 个不同:\n%+v\n%+v", i, results[i].Items, results[0].Items)
		}
	}
	// 一致性：10 个请求同时到 ⇒ 10 次 miss、0 次 hit（单飞省的是回源，不是 miss 计数）。
	if hits, misses, _, _ := ta.CacheStats(); hits != 0 || misses != n {
		t.Fatalf("hits/misses = %d/%d, want 0/%d", hits, misses, n)
	}
}

// TestSearchSnapshotDeepPaging 钉住 §11.5 的深翻页：游标带 offset 提示，逐页与回源路径
// 逐字段相等，且**全程只构建一次快照**（深翻页不重建、不整查）。
func TestSearchSnapshotDeepPaging(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()

	cursor := ""
	var seen []domain.ModelID
	for page := 0; page < 10; page++ {
		req := SearchRequest{Limit: 1, Cursor: cursor}
		got, err := cached.Search(ctx, userRegular, req)
		if err != nil {
			t.Fatalf("cached page %d: %v", page, err)
		}
		want, err := plain.Search(ctx, userRegular, req)
		if err != nil {
			t.Fatalf("plain page %d: %v", page, err)
		}
		if !reflect.DeepEqual(got.Items, want.Items) {
			t.Fatalf("page %d: Items = %+v, want %+v", page, got.Items, want.Items)
		}
		if got.TotalEstimate != want.TotalEstimate {
			t.Fatalf("page %d: TotalEstimate = %d, want %d", page, got.TotalEstimate, want.TotalEstimate)
		}
		if len(got.Items) == 0 {
			break
		}
		seen = append(seen, got.Items[0].ID)
		if got.NextCursor == "" {
			break
		}
		// 发出去的游标必须带 offset 提示（§11.3）：第 k 页的首行在快照里的下标是 k。
		pos, err := cached.planner.Decode(got.NextCursor)
		if err != nil {
			t.Fatalf("page %d: Decode(NextCursor): %v", page, err)
		}
		if pos.Offset != page {
			t.Fatalf("page %d: 游标 Offset = %d, want %d（发游标时必须写入下标）",
				page, pos.Offset, page)
		}
		cursor = got.NextCursor
	}

	want := []domain.ModelID{"solo", "b-2.0", "a-1.10"}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("逐页走完 = %v, want %v（重复或缺口的另一种形态）", seen, want)
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（深翻页全程不整查）", got)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（深翻页不许每页重建）", got)
	}
	// 每页都按快照切片回表：第 0 页是 miss（同样走快照出页），其后各页是命中。
	if got := cached.models.byIDsCallCount(); got != len(want) {
		t.Fatalf("ByIDs 次数 = %d, want %d（每页一次）", got, len(want))
	}
}

// TestSearchSnapshotCursorBeyondEnd 钉住 §11.5 的"游标越界"：快照路径与回源路径
// 对"越过末页的游标"给出同一个答案（空 Items + 同一个总数），而不是 409。
//
// 为什么容易分叉：快照里没有"游标那一行"时，若按"找不到就 ErrCursorStale"处理，
// 客户端会被迫重拉第一页；而回源路径是 keyset 分页，它只会返回空页。两条路径必须同形。
func TestSearchSnapshotCursorBeyondEnd(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()

	// 先构建快照（否则第二次请求走的就是回源路径，测不出"快照里定位失败"）。
	if _, err := cached.Search(ctx, userRegular, SearchRequest{Limit: 10}); err != nil {
		t.Fatalf("warm-up: %v", err)
	}

	all, err := plain.Search(ctx, userRegular, SearchRequest{Limit: 10})
	if err != nil {
		t.Fatalf("plain: %v", err)
	}
	last := all.Items[len(all.Items)-1]

	for _, tc := range []struct {
		name   string
		offset int
	}{
		{"offset 指向末行（说明快照没变）", len(all.Items) - 1},
		{"offset 已失效（要求回退到有序定位）", 0},
		{"offset 超界", 999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := pastEndCursor(t, cached, last, tc.offset)
			got, err := cached.Search(ctx, userRegular, SearchRequest{Limit: 10, Cursor: cursor})
			if err != nil {
				t.Fatalf("cached: %v", err)
			}
			want, err := plain.Search(ctx, userRegular, SearchRequest{Limit: 10, Cursor: cursor})
			if err != nil {
				t.Fatalf("plain: %v", err)
			}
			if len(got.Items) != 0 || len(want.Items) != 0 {
				t.Fatalf("越界游标返回了 %d/%d 行, want 0/0", len(got.Items), len(want.Items))
			}
			if got.TotalEstimate != want.TotalEstimate {
				t.Fatalf("TotalEstimate = %d, want %d（越界不等于总数变成 0）",
					got.TotalEstimate, want.TotalEstimate)
			}
			if got.NextCursor != "" {
				t.Fatalf("空页不该发 NextCursor: %q", got.NextCursor)
			}
		})
	}
}

// TestSearchSnapshotInvalidatedWhenRepresentativeHidden 是**安全用例**（§11.5）：
//
// 构建快照后，把某个代表版本改成不可见（挂受限标签），**故意不 bump 代次**
// （模拟漏 bump：代次不可信，快照只剩 TTL 兜底）。命中路径必须
//
//  1. 不返回那一行（行数不匹配 ⇒ 快照失效 ⇒ 回源）；
//  2. 与回源路径的结果逐字段相等。
//
// 这条用例的牙在"纵深防御"上：§11.1 只缓存 id，命中路径仍带可见性谓词，所以即使
// 代次完全没变、快照完全没过期，也不可能多给一条模型。
//
// 变异自检：把命中路径的行数校验去掉（取不回就跳过），本用例会返回缺行的页面而不是
// 与回源一致的结果 → 红。
func TestSearchSnapshotInvalidatedWhenRepresentativeHidden(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	first, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	if itemByID(first.Items, "a-1.10") == nil {
		t.Fatalf("用例假设失败：warm-up 没拿到 a-1.10: %+v", first.Items)
	}

	// 把组 A 的代表版本改为"只授权给 grp-other"：对 userRegular 不可见。
	// 两个实例都要改（对照口径必须是同一份数据），且都**不** bump 代次。
	for _, ta := range []*testApp{cached, plain} {
		m := ta.models.byID["a-1.10"]
		m.restricted = true
		m.allowedGroups = []domain.GroupID{"grp-other"}
	}

	before := cached.models.repCallCount()
	hit, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("cached: %v", err)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain: %v", err)
	}

	if itemByID(hit.Items, "a-1.10") != nil {
		t.Fatalf("命中路径返回了刚被挡掉的行: %+v", hit.Items)
	}
	if !reflect.DeepEqual(hit.Items, want.Items) {
		t.Fatalf("命中路径与回源路径不一致:\n got %+v\nwant %+v", hit.Items, want.Items)
	}
	// 组数不变（组 A 还有 a-1.9），变的是 A 的代表与它的版本数：1.10 被挡掉后
	// 代表退回 1.9、可见版本数从 3 变 2——两个数字都必须与回源路径一致。
	if hit.TotalEstimate != want.TotalEstimate || hit.TotalEstimate != 3 {
		t.Fatalf("TotalEstimate = %d, want %d/3（组数不变：A/B/solo）",
			hit.TotalEstimate, want.TotalEstimate)
	}
	repA := itemByID(hit.Items, "a-1.9")
	if repA == nil {
		t.Fatalf("组 A 的代表没有退回 a-1.9: %+v", hit.Items)
	}
	if repA.VersionCount != 2 {
		t.Fatalf("a-1.9 的 versionCount = %d, want 2（被挡掉的 1.10 不计数）", repA.VersionCount)
	}
	// 行数不匹配 → 删除快照并按未命中回源：这一次请求必然多建一份快照（重新聚合）。
	if got := cached.models.repCallCount(); got != before+1 {
		t.Fatalf("快照构建次数 = %d, want %d（快照失效必须重建）", got, before+1)
	}
}

// TestSearchSnapshotDeletedRowRebuildsOnce 钉住"失效只发生一次"：
// 快照里的一行被删后，第一次请求失效回源并重建快照，之后重新走命中路径
// （不能每次请求都失效——那会把缓存变成纯粹的开销）。
func TestSearchSnapshotDeletedRowRebuildsOnce(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	delete(cached.models.byID, "solo")
	delete(plain.models.byID, "solo")

	second, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain: %v", err)
	}
	if !reflect.DeepEqual(second.Items, want.Items) || second.TotalEstimate != want.TotalEstimate {
		t.Fatalf("失效回源后的结果与回源路径不一致:\n got %+v/%d\nwant %+v/%d",
			second.Items, second.TotalEstimate, want.Items, want.TotalEstimate)
	}
	if itemByID(second.Items, "solo") != nil {
		t.Fatalf("已删除的行仍出现在结果里: %+v", second.Items)
	}

	// 第三次：重建后的快照可用 ⇒ 不再整查。
	third, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	if !reflect.DeepEqual(third.Items, want.Items) {
		t.Fatalf("重建后的快照给出的 Items 与回源不同: %+v", third.Items)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（失效只允许发生一次；第 3 次必须命中重建后的快照）", got)
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（全程走快照出页）", got)
	}
}

// TestSearchSnapshotTooLargeKeepsSection10Hit 钉住"快照太大就不存"的退路：
// 预算装不下整份列表时不得缓存半份快照（那会让 TotalEstimate 变成截断值），
// 而是退回 §10 的命中路径（只查列表 + 分面/总数来自缓存）。
func TestSearchSnapshotTooLargeKeepsSection10Hit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.IdSnapshotMaxBytes = 8 // 连一条 id 都装不下：快照必须被拒
	ta := newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, ta)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	first, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	if first.TotalEstimate != 3 || len(first.Items) != 3 {
		t.Fatalf("第一次结果不完整: total=%d items=%d", first.TotalEstimate, len(first.Items))
	}
	if got := ta.models.repCallCount(); got != 1 {
		t.Fatalf("快照尝试次数 = %d, want 1", got)
	}

	second, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	// §10 的命中路径：跳过聚合，仍整查列表（这时它是唯一正确又便宜的退路）。
	spec, _ := ta.models.searchSpecAt(1)
	if !spec.SkipFacets || !spec.SkipTotal {
		t.Fatalf("快照不可用时没有退回 §10 的跳过聚合路径: %+v", spec)
	}
	if got := ta.models.repCallCount(); got != 1 {
		t.Fatalf("快照尝试次数 = %d, want 1（命中路径不许反复尝试构建超大快照）", got)
	}
	if !reflect.DeepEqual(second.Items, first.Items) || second.TotalEstimate != first.TotalEstimate {
		t.Fatalf("退路结果与回源不一致:\n got %+v/%d\nwant %+v/%d",
			second.Items, second.TotalEstimate, first.Items, first.TotalEstimate)
	}
}

// TestIDSnapshotByteBudget 是 §11.5 的内存项：默认预算（32 MiB）必须**真装得下**
// IdSnapshotSize 份（8 份）25k 组的快照，同时条数上限与字节上限都要各自生效。
//
// 为什么强调"真装得下"：4 MiB 时实测 8 份装不下（单份 1318 KiB × 8 ≈ 10.3 MiB），
// 于是"8 份 / 4 MiB"这条默认值自相矛盾——热门组合一轮转就互相淘汰，退回 §10 的水位。
// 这里把两个上限分开钉：条数上限用第 9 份触发，字节上限用一份更小的预算触发。
func TestIDSnapshotByteBudget(t *testing.T) {
	cfg := DefaultConfig()
	c := newIDCache(cfg)

	const groups = 25000
	snap := idSnapshot{
		ids:    make([]domain.ModelID, groups),
		counts: make([]int32, groups),
		micros: make([]int64, groups),
		// 真实 id 是 26 字符的 ULID（PrefixModel + 随机段），这里按同长度造。
		storedAt: fixedNow,
	}
	for i := 0; i < groups; i++ {
		snap.ids[i] = domain.ModelID(fmt.Sprintf("mdl-%022d", i))
		snap.micros[i] = fixedNow.UnixMicro() - int64(i)
		snap.counts[i] = 1
	}
	per := snap.sizeOf()
	t.Logf("单份 25k 组快照估算 %d KiB；8 份 ≈ %d KiB，预算 %d KiB",
		per/1024, 8*per/1024, cfg.IdSnapshotMaxBytes/1024)

	// 1) 条数上限 8 份全部装得下（字节预算不提前淘汰）。
	for i := 0; i < cfg.IdSnapshotSize; i++ {
		c.store(searchCacheKey{byte(i)}, snap)
	}
	if n := len(c.entries); n != cfg.IdSnapshotSize {
		t.Fatalf("装下 %d 份, want %d（单份 %d KiB，预算 %d KiB）——默认值自相矛盾",
			n, cfg.IdSnapshotSize, per/1024, cfg.IdSnapshotMaxBytes/1024)
	}
	_, _, evictions, bytes := c.stats()
	if bytes > cfg.IdSnapshotMaxBytes {
		t.Fatalf("占用 %d > 预算 %d", bytes, cfg.IdSnapshotMaxBytes)
	}
	if evictions != 0 {
		t.Fatalf("evictions = %d, want 0（8 份应当都放得下）", evictions)
	}

	// 2) 条数上限：第 9 份挤掉最旧的一份。
	c.store(searchCacheKey{99}, snap)
	_, _, evictions, _ = c.stats()
	if evictions != 1 {
		t.Fatalf("evictions = %d, want 1（条数上限 %d）", evictions, cfg.IdSnapshotSize)
	}
	if n := len(c.entries); n != cfg.IdSnapshotSize {
		t.Fatalf("快照份数 = %d, want %d", n, cfg.IdSnapshotSize)
	}

	// 3) 字节上限独立生效：预算只够一份半时，第二份必须挤掉第一份。
	tight := DefaultConfig()
	tight.IdSnapshotMaxBytes = per + per/2
	c2 := newIDCache(tight)
	c2.store(searchCacheKey{1}, snap)
	c2.store(searchCacheKey{2}, snap)
	if _, _, ev, got := c2.stats(); ev == 0 || got > tight.IdSnapshotMaxBytes {
		t.Fatalf("字节预算没生效: bytes=%d 预算=%d evictions=%d", got, tight.IdSnapshotMaxBytes, ev)
	}
}

// 为什么两种模式都要覆盖：快照的键含 Ungrouped（两种模式是不同的集合），
// 而 ListRepresentativeIDs 在两条分支上是**两份 SQL**（收敛聚合 vs 逐版本），
// 只测一种模式等于让另一种的"顺序与整查一致"完全没证据。
func TestSearchSnapshotUngrouped(t *testing.T) {
	cached, plain := newSnapshotApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 2, Ungrouped: true}

	first, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	second, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain: %v", err)
	}

	for i, got := range []*SearchResult{first, second} {
		if !reflect.DeepEqual(got.Items, want.Items) {
			t.Fatalf("第 %d 次 Items = %+v, want %+v", i+1, got.Items, want.Items)
		}
		if got.TotalEstimate != 6 {
			t.Fatalf("第 %d 次 TotalEstimate = %d, want 6（6 个版本）", i+1, got.TotalEstimate)
		}
		for _, it := range got.Items {
			if it.VersionCount != 1 {
				t.Fatalf("逐版本模式 VersionCount = %d, want 1", it.VersionCount)
			}
		}
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（逐版本模式同样只走快照出页）", got)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1", got)
	}
	if got := cached.models.byIDsCallCount(); got != 2 {
		t.Fatalf("ByIDs 次数 = %d, want 2（miss 一次 + 命中一次）", got)
	}
}

// TestSearchSnapshotEmptyResultIsCached 钉住"空结果也进快照"（Fix round 2 的顺带收益）。
//
// 为什么值得单独钉：`kw_no_hit` 这类查询在 50k 上是"每次都把可见集扫一遍算分面/计数"的重活，
// 而结果永远是空页。空快照（ids 长度为 0，约 96 字节）命中后只需一次内存查表即可返回
// 空页 + 缓存里的总数与分面，不再碰数据库。
//
// 变异自检：把 buildIDSnapshot 里"len(ids)==0 就返回 nil"的早退加回去 → 第二次请求会
// 重新构建快照（repCallCount 变 2）→ 本用例红。
func TestSearchSnapshotEmptyResultIsCached(t *testing.T) {
	ta := newTestApp(t) // 空库：两条路径都返回空页
	ctx := t.Context()
	req := SearchRequest{Query: "zzzz-nohit", Limit: 10}

	first, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	if len(first.Items) != 0 || first.TotalEstimate != 0 {
		t.Fatalf("空库第一次 = %d 条/总数 %d, want 0/0", len(first.Items), first.TotalEstimate)
	}
	if got := ta.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1", got)
	}
	if got := ta.models.byIDsCallCount(); got != 0 {
		t.Fatalf("ByIDs 次数 = %d, want 0（空窗口不该发回表查询）", got)
	}
	if _, _, _, bytes := ta.SnapshotStats(); bytes == 0 {
		t.Fatalf("空结果没有落快照（SnapshotStats.bytes=0）：空页每次都会重扫可见集")
	}

	second, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if len(second.Items) != 0 || second.TotalEstimate != 0 {
		t.Fatalf("空库第二次 = %d 条/总数 %d, want 0/0", len(second.Items), second.TotalEstimate)
	}
	if got := ta.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（空快照命中后不该重建）", got)
	}
	// 空 ids 切不出任何一批：单遍聚合与分面 SQL 都**一条不发**（§13 对空结果的收益），
	// 命中之后更是不会再碰数据库。
	if got := ta.models.facetCountsCallCount(); got != 0 {
		t.Fatalf("单遍聚合查询次数 = %d, want 0（空 ids 没有批可发）", got)
	}
	if got := ta.models.facetsCallCount(); got != 0 {
		t.Fatalf("分面 SQL 次数 = %d, want 0（空 ids 走单遍，连一条 SQL 都不该发）", got)
	}
	if got := ta.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// stale-while-revalidate（设计稿 §12）
// ---------------------------------------------------------------------------
//
// 这一节的用例都发生在用例层（App.Search），因为 SWR 的语义是"**响应**先回旧数据、
// 重建挪到后台"——只有从 Search 的返回时刻才看得出它有没有等待重建。
//
// 时间维度用 mutableClock 推进（TTL 是 30 s，真 sleep 不现实）；"后台刷新有没有完成"
// 用 App.swrRefreshing 确定性地等（fixed sleep 会在慢机器上随机红）。

// errSWRInjected 是"后台刷新失败"用例注入的错误。
var errSWRInjected = errors.New("swr: injected background failure")

// newSWRApps 造一对数据相同、时钟可推进的实例：cached 开缓存（含 SWR），plain 关缓存。
//
// plain 是**权威口径**：§12.4 要求"刷新后的结果与同步重建逐字段相等"，而"关缓存的同一份
// 数据"正是同步重建的定义，比自己和自己比更有说服力。
func newSWRApps(t *testing.T) (cached, plain *testApp, clock *mutableClock) {
	t.Helper()
	clock = newMutableClock()
	cached = newTestAppDeps(t, clock, DefaultConfig(), func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, cached)

	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	plain = newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, plain)
	return cached, plain, clock
}

// addExtraGroupModel 给各实例各加一个新模型（组数 3 → 4），**故意不 bump 代次**。
//
// SWR 用例靠它区分两种响应：旧快照（总数 3）与新结果（总数 4）。
// 只能在"没有后台刷新在飞"时调用：后台 goroutine 会并发读 byID，而假件的 add 不加锁
// （用例层写数据本来就不与请求并发发生——这也正是真实读路径的假设）。
func addExtraGroupModel(t *testing.T, apps ...*testApp) {
	t.Helper()
	for _, ta := range apps {
		ta.models.add(&fakeModel{
			id: "c-1.0", displayName: "C 1.0", state: domain.ModelPublished,
			rowVersion: 1,
			// updated_at 取最大：新行排在第一页最前，总数也从 3 变 4。
			updatedAt: fixedNow.Add(10 * time.Minute),
		})
	}
}

// mustSWRInvariants 断言 §12.3 的计数口径不变式（每次读计数都该成立）。
//
// 最重要的一条是 `FacetRefreshes + SnapshotRefreshes == Refreshes`：它把"一次到期只
// 触发一次后台重建"变成可断言的事实——若哪天分面与 id 快照各自触发一次（§12 里最容易
// 做错的形态），这条会立刻红。
func mustSWRInvariants(t *testing.T, st SWRStats) {
	t.Helper()
	if st.FacetRefreshes+st.SnapshotRefreshes != st.Refreshes {
		t.Fatalf("SWR 触发方拆分 = facet %d + snapshot %d, want == refreshes %d",
			st.FacetRefreshes, st.SnapshotRefreshes, st.Refreshes)
	}
	if st.Errors > st.Refreshes {
		t.Fatalf("backgroundErrors = %d > refreshes = %d（一次重建最多失败一次）",
			st.Errors, st.Refreshes)
	}
}

// waitSWR 等所有在飞的后台刷新结束（最多 5 s）。
func waitSWR(t *testing.T, ta *testApp) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		ta.App.swrRefreshing.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("后台刷新 5 s 内没有结束")
	}
}

// waitSignal 等一个信号（最多 d）；超时直接失败。
//
// 为什么必须带超时：这些用例靠"后台刷新确实起来了"来推进。若实现漏掉了刷新，
// 裸的 <-ch 会让整个用例挂到 go test 的总超时上——那时既看不出是哪条断言坏了，
// 也看不出是"没有刷新"还是"卡在别处"。
func waitSignal(t *testing.T, ch <-chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("%v：%v 内没有发生", what, d)
	}
}

// searchWithin 在 d 内完成一次检索；超时直接失败。
//
// 为什么不用普通调用：SWR 的"立刻返回旧快照"正是被断言的行为。若实现把 stale 当 miss
// （同步重建），请求会卡在用例故意卡住的 hook 上——没有超时的话整个用例只会挂到
// go test 的十分钟总超时，看不出是哪条断言坏了。
func searchWithin(t *testing.T, ta *testApp, req SearchRequest, d time.Duration) *SearchResult {
	t.Helper()
	type result struct {
		res *SearchResult
		err error
	}
	ch := make(chan result, 1)
	go func() {
		res, err := ta.Search(context.Background(), userRegular, req)
		ch <- result{res: res, err: err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("Search: %v", got.err)
		}
		return got.res
	case <-time.After(d):
		t.Fatalf("检索 %v 内没有返回：stale 被当成 miss 了（§12.2 要求先用旧快照出页）", d)
		return nil
	}
}

// TestSearchCacheSWRServesStaleAndRefreshesInBackground 是 §12 的主用例：
//
//	推进到 TTL 之后、陈旧上限之内 → 请求**立刻**用旧快照出页（行仍实时取），
//	同时后台重建恰好 1 次；刷新完成后下一次请求拿到新数字，且与回源逐字段相等。
//
// 变异自检（两条都实测过）：
//   - 把 stale 当 fresh（不触发后台刷新）→ 下面 refreshes/staleServed 断言红；
//   - 把 stale 当 miss（同步重建）→ searchWithin 在卡住的 repHook 上超时。
func TestSearchCacheSWRServesStaleAndRefreshesInBackground(t *testing.T) {
	cached, plain, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("warm-up 快照构建次数 = %d, want 1", got)
	}

	// 数据变了（不 bump 代次）：旧快照仍是 3 组，重建之后才该是 4。
	addExtraGroupModel(t, cached, plain)

	clock.advance(DefaultConfig().CacheTTL + time.Second) // 进入 stale 区间（§12.1）
	// 卡住后台重建：若实现把 stale 当 miss，请求会阻塞在这里 → searchWithin 超时。
	release := make(chan struct{})
	cached.models.setRepHook(func() { <-release })

	stale := searchWithin(t, cached, req, 3*time.Second)
	if len(stale.Items) != 3 || stale.TotalEstimate != 3 {
		close(release)
		t.Fatalf("stale 响应 = %d 条/总数 %d, want 旧快照的 3/3（必须先返回旧快照）",
			len(stale.Items), stale.TotalEstimate)
	}
	close(release)
	waitSWR(t, cached)

	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（1 次未命中 + 1 次后台刷新）", got)
	}
	st := cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.StaleServed != 1 || st.Refreshes != 1 || st.Errors != 0 {
		t.Fatalf("SWR 计数 = staleServed %d / refreshes %d / errors %d, want 1/1/0",
			st.StaleServed, st.Refreshes, st.Errors)
	}
	if st.FacetRefreshes != 1 || st.SnapshotRefreshes != 0 {
		t.Fatalf("触发方 = facet %d / snapshot %d, want 1/0（合并刷新由分面先触发一次）",
			st.FacetRefreshes, st.SnapshotRefreshes)
	}

	// 刷新完成后：新请求拿到新数字，且 Items/总数/分面与"关缓存实例"逐字段相等（§12.4）。
	next, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search after refresh: %v", err)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	if next.TotalEstimate != 4 {
		t.Fatalf("刷新后 TotalEstimate = %d, want 4（后台重建没有生效）", next.TotalEstimate)
	}
	if !reflect.DeepEqual(next.Items, want.Items) {
		t.Fatalf("刷新后 Items 与回源不一致:\n got %+v\nwant %+v", next.Items, want.Items)
	}
	if next.TotalEstimate != want.TotalEstimate || !reflect.DeepEqual(next.Facets, want.Facets) {
		t.Fatalf("刷新后 总数/分面 与回源不一致: got %d %+v, want %d %+v",
			next.TotalEstimate, next.Facets, want.TotalEstimate, want.Facets)
	}
	// 刷新后已 fresh：不再触发刷新、也不再算 stale。
	if st2 := cached.SWRStats(); st2.StaleServed != 1 || st2.Refreshes != 1 {
		t.Fatalf("刷新后的命中又触发了 SWR: staleServed=%d refreshes=%d", st2.StaleServed, st2.Refreshes)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（刷新后应直接命中）", got)
	}
}

// TestSearchCacheSWRRefreshesOncePerExpiry 是"每个过期条目只触发一次刷新"的直接钉住（§12.2）：
//
//	TTL 到期后**连续 10 个请求**全部返回旧快照（staleServed=10），后台重建**恰好 1 次**
//	（分面触发，合并刷新同时重建两份，所以 id 快照不会因此再触发一次）。
//
// 布置：用 hook 把后台重建卡住，让 10 个请求都落在 stale 窗口里——这样断言的不是
// "刷新够快，来不及重复触发"，而是"这一代际只被认领一次"。
//
// 变异自检（实测）：
//   - 去掉按条目代际的认领（只留单飞）→ 用例仍绿（这条窗口内单飞够用）；
//   - 把认领做到"每次请求各自认领"→ refreshes 变 10 → 红。
//     "刷新结束后仍然过期"那条边界由 TestSearchCacheSWRBackgroundFailureIsInvisible 钉住。
func TestSearchCacheSWRRefreshesOncePerExpiry(t *testing.T) {
	cached, _, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	addExtraGroupModel(t, cached) // 旧快照 3 条，刷新后应为 4
	clock.advance(DefaultConfig().CacheTTL + time.Second)

	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	cached.models.setRepHook(func() {
		entered <- struct{}{}
		<-release
	})

	const n = 10
	for i := 0; i < n; i++ {
		got := searchWithin(t, cached, req, 3*time.Second)
		if got.TotalEstimate != 3 {
			close(release)
			t.Fatalf("第 %d 个请求 TotalEstimate = %d, want 3（这一页必须是旧快照）",
				i+1, got.TotalEstimate)
		}
		if i == 0 {
			// 等后台 goroutine 真的进了重建再继续：计数记在 goroutine 里，
			// 不等就会读到"还没被调度"的 0（那是用例的竞态，不是实现的）。
			waitSignal(t, entered, 3*time.Second, "后台刷新没有进入重建")
		}
	}
	st := cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.Refreshes != 1 {
		close(release)
		t.Fatalf("后台刷新次数 = %d, want 1（10 个请求共用同一次到期，只许刷新一次）", st.Refreshes)
	}
	if st.StaleServed != n {
		close(release)
		t.Fatalf("staleServed = %d, want %d（10 个请求都该用旧快照出页）", st.StaleServed, n)
	}
	if st.FacetRefreshes != 1 || st.SnapshotRefreshes != 0 {
		close(release)
		t.Fatalf("触发方 = facet %d / snapshot %d, want 1/0", st.FacetRefreshes, st.SnapshotRefreshes)
	}
	if got := cached.models.repCallCount(); got != 2 {
		close(release)
		t.Fatalf("快照构建次数 = %d, want 2（1 未命中 + 1 后台；不许被 10 个请求放大）", got)
	}
	close(release)
	waitSWR(t, cached)
	if extra := len(entered); extra != 0 {
		t.Fatalf("释放后又多出 %d 次重建：同一代际只允许刷新一次", extra)
	}

	// 刷新完成后：下一次请求拿到新数字，且不再触发刷新。
	next := searchWithin(t, cached, req, 3*time.Second)
	if next.TotalEstimate != 4 {
		t.Fatalf("刷新后 TotalEstimate = %d, want 4", next.TotalEstimate)
	}
	if st2 := cached.SWRStats(); st2.Refreshes != 1 || st2.StaleServed != n {
		t.Fatalf("刷新后的请求又动了计数: staleServed=%d refreshes=%d",
			st2.StaleServed, st2.Refreshes)
	}
}

// TestSearchCacheSWRBackgroundFailureIsInvisible 钉住 §12.2 的失败语义：
//
//	后台刷新失败（DB 抖动）→ 响应成功且仍是旧快照、只记 errors 与日志；
//	**同一代际不再重试**（否则 TTL 内每个请求都会再起一次 443 ms 重建）；
//	超过陈旧上限 → 转同步重建（staleServed 不增）。
func TestSearchCacheSWRBackgroundFailureIsInvisible(t *testing.T) {
	cached, plain, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	clock.advance(DefaultConfig().CacheTTL + time.Second)

	// 注入失败并卡住"重建分面"：分面构建失败 = 本次后台重建整体失败（快照与分面必须一起发布）。
	// §13 之后重建分面有两条路径（单遍取标签 / 退路的分面 SQL），所以注入要覆盖两条——
	// 只注入一侧的话，另一侧会成功，用例测的就不是"重建失败"了。
	cached.models.setFacetBuildErr(errSWRInjected)
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	cached.models.setFacetBuildHook(func() {
		entered <- struct{}{}
		<-release
	})

	first := searchWithin(t, cached, req, 3*time.Second)
	waitSignal(t, entered, 3*time.Second, "后台刷新没有进入重建")
	second := searchWithin(t, cached, req, 3*time.Second) // 刷新在飞：仍拿旧快照
	close(release)
	waitSWR(t, cached)

	for i, got := range []*SearchResult{first, second} {
		if len(got.Items) != 3 || got.TotalEstimate != 3 {
			t.Fatalf("第 %d 个响应的 = %d 条/总数 %d, want 3/3（后台失败不影响响应）",
				i+1, len(got.Items), got.TotalEstimate)
		}
	}
	st := cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.StaleServed != 2 || st.Refreshes != 1 || st.Errors != 1 {
		t.Fatalf("SWR 计数 = staleServed %d / refreshes %d / errors %d, want 2/1/1",
			st.StaleServed, st.Refreshes, st.Errors)
	}

	// 同一代际不再重试：连打 5 个请求，刷新与错误计数都不许涨（仍返回旧快照）。
	const extra = 5
	for i := 0; i < extra; i++ {
		got := searchWithin(t, cached, req, 3*time.Second)
		if got.TotalEstimate != 3 {
			t.Fatalf("第 %d 个重试窗口请求 TotalEstimate = %d, want 3（继续用旧快照）",
				i+1, got.TotalEstimate)
		}
	}
	waitSWR(t, cached) // 若实现漏了认领，这里会把"多出来的刷新"等出来再断言（不是睡）
	st = cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.Refreshes != 1 || st.Errors != 1 {
		t.Fatalf("失败后同一代际又重试了: refreshes=%d errors=%d, want 1/1（不放大成重试风暴）",
			st.Refreshes, st.Errors)
	}
	if st.StaleServed != 2+extra {
		t.Fatalf("staleServed = %d, want %d", st.StaleServed, 2+extra)
	}

	// 修好注入的错误，并越过陈旧上限：必须转同步重建（staleServed 不增）。
	cached.models.setFacetBuildErr(nil)
	clock.advance(DefaultConfig().CacheTTL * time.Duration(DefaultConfig().StaleMaxFactor))
	third, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("超过陈旧上限的请求失败: %v", err)
	}
	if st3 := cached.SWRStats(); st3.StaleServed != 2+extra || st3.Refreshes != 1 {
		t.Fatalf("超过陈旧上限仍在走 SWR: staleServed=%d refreshes=%d", st3.StaleServed, st3.Refreshes)
	}
	if got := cached.models.repCallCount(); got != 3 {
		t.Fatalf("快照构建次数 = %d, want 3（1 未命中 + 1 次后台失败 + 1 次同步重建）", got)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	if !reflect.DeepEqual(third.Items, want.Items) || third.TotalEstimate != want.TotalEstimate {
		t.Fatalf("同步重建结果与回源不一致:\n got %+v/%d\nwant %+v/%d",
			third.Items, third.TotalEstimate, want.Items, want.TotalEstimate)
	}
}

// TestSearchCacheSWREpochChangeRebuildsSynchronously 钉住 §12.1 的"代次变化不走 SWR"：
//
// 键变（代次 bump）之后**没有**"同键旧条目"可用——即使旧键的条目此刻正处在 stale 区间，
// 也不许拿来出页。这条用例的布置就是冲着"跨代次找旧条目"的变异去的：旧键 stale、
// 数据已变（3 → 4），若实现错拿旧快照，TotalEstimate 会是 3。
func TestSearchCacheSWREpochChangeRebuildsSynchronously(t *testing.T) {
	cached, plain, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	// 旧键此刻即将进入 stale 区间，且数据已变（新行 c-1.0）。
	addExtraGroupModel(t, cached, plain)
	clock.advance(DefaultConfig().CacheTTL + time.Second)

	if err := cached.settings.BumpCatalog(ctx, fixedNow); err != nil {
		t.Fatalf("BumpCatalog: %v", err)
	}
	got := searchWithin(t, cached, req, 3*time.Second)
	if got.TotalEstimate != 4 {
		t.Fatalf("代次变化后 TotalEstimate = %d, want 4（必须同步重建，不许用旧代次快照）",
			got.TotalEstimate)
	}
	st := cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.StaleServed != 0 || st.Refreshes != 0 {
		t.Fatalf("代次变化走了 SWR: staleServed=%d refreshes=%d, want 0/0", st.StaleServed, st.Refreshes)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（新键同步重建一次）", got)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	if !reflect.DeepEqual(got.Items, want.Items) || got.TotalEstimate != want.TotalEstimate {
		t.Fatalf("代次变化后的结果与回源不一致:\n got %+v/%d\nwant %+v/%d",
			got.Items, got.TotalEstimate, want.Items, want.TotalEstimate)
	}
}

// TestSearchCacheSWRDisabledRebuildsSynchronously 钉住配置开关（YSMCLOSET_CACHE_SWR=0）：
// 关掉 SWR 后 stale 一律按 miss 处理——TTL 到期就是同步重建，行为退回 §10/§11 的样子。
func TestSearchCacheSWRDisabledRebuildsSynchronously(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheSWRDisabled = true
	clock := newMutableClock()
	cached := newTestAppDeps(t, clock, cfg, func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, cached)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	addExtraGroupModel(t, cached)
	clock.advance(cfg.CacheTTL + time.Second) // 进入 stale 区间，但 SWR 被关掉

	got := searchWithin(t, cached, req, 3*time.Second)
	if got.TotalEstimate != 4 {
		t.Fatalf("TotalEstimate = %d, want 4（SWR 关闭时 TTL 到期必须同步重建）", got.TotalEstimate)
	}
	if st := cached.SWRStats(); st.StaleServed != 0 || st.Refreshes != 0 {
		t.Fatalf("SWR 被关掉还在记账: staleServed=%d refreshes=%d, want 0/0",
			st.StaleServed, st.Refreshes)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（同步重建一次）", got)
	}
	waitSWR(t, cached) // 没有后台 goroutine：Wait 必须立刻返回（否则就是关了还在起）
}

// TestSearchCacheSWRStaleSnapshotStillFailsClosed 是 §12.2 的安全腿（SWR 不许给安全打折）：
//
// 陈旧快照里若出现"取回行数不足"（有人绕过代次改了可见性），**不允许**用旧 ids 拼一页
// 返回，而是按 §11.2 第 4 步判失效、删条目、**同步**回源——SWR 只允许"数字与顺序偏旧"，
// 不允许"多给或少给一条模型"。
//
// 与 TestSearchSnapshotInvalidatedWhenRepresentativeHidden 的区别只在于"把快照推进到 stale
// 区间"：那条用例走的是 fresh 命中路径，这条走的是 SWR 的旧快照路径——两条路径都必须关闭。
func TestSearchCacheSWRStaleSnapshotStillFailsClosed(t *testing.T) {
	cached, plain, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}

	// 把组 A 的代表版本改为"只授权给 grp-other"：对 userRegular 不可见。
	// 两个实例都改、且都**不** bump 代次（模拟漏 bump：快照只剩 TTL 兜底）。
	for _, ta := range []*testApp{cached, plain} {
		m := ta.models.byID["a-1.10"]
		m.restricted = true
		m.allowedGroups = []domain.GroupID{"grp-other"}
	}
	clock.advance(DefaultConfig().CacheTTL + time.Second) // 旧快照进入 stale 区间

	before := cached.models.repCallCount()
	got := searchWithin(t, cached, req, 3*time.Second)
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}

	if itemByID(got.Items, "a-1.10") != nil {
		t.Fatalf("陈旧快照路径返回了刚被挡掉的行: %+v", got.Items)
	}
	if !reflect.DeepEqual(got.Items, want.Items) || got.TotalEstimate != want.TotalEstimate {
		t.Fatalf("陈旧快照失效后的结果与回源不一致:\n got %+v/%d\nwant %+v/%d",
			got.Items, got.TotalEstimate, want.Items, want.TotalEstimate)
	}
	repA := itemByID(got.Items, "a-1.9")
	if repA == nil || repA.VersionCount != 2 {
		t.Fatalf("组 A 的代表没有退回 a-1.9（版本数 2）: %+v", got.Items)
	}
	// 失效那一次必须**同步**重建（请求返回时已多一份快照），且不算 staleServed
	// ——这一页不是"用旧快照出的"，而是重新查出来的。
	if st := cached.SWRStats(); st.StaleServed != 0 || st.Refreshes != 0 {
		t.Fatalf("失效回源走了 SWR: staleServed=%d refreshes=%d, want 0/0", st.StaleServed, st.Refreshes)
	}
	if n := cached.models.repCallCount(); n != before+1 {
		t.Fatalf("快照构建次数 = %d, want %d（失效必须同步重建一次）", n, before+1)
	}
}

// TestSearchCacheSWRBackgroundPanicDoesNotKillProcess 钉住"后台刷新 panic 不许带走进程"：
//
// 后台 goroutine 里未捕获的 panic 会直接终止整个进程（net/http 的 recover 只覆盖请求
// goroutine），所以 SWR 必须在自己的 goroutine 里兜住它——一条纯加速路径不该有能力
// 打挂服务。兜住之后按失败处理：计数 +1、旧快照继续服务到陈旧上限（同一代际不重试），
// 上限之后的同步重建必须能把它救回来。
func TestSearchCacheSWRBackgroundPanicDoesNotKillProcess(t *testing.T) {
	cached, plain, clock := newSWRApps(t)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	clock.advance(DefaultConfig().CacheTTL + time.Second)

	cached.models.setFacetBuildHook(func() { panic("swr: injected panic") })
	got := searchWithin(t, cached, req, 3*time.Second) // 响应照旧（陈旧快照）
	if got.TotalEstimate != 3 {
		t.Fatalf("TotalEstimate = %d, want 3（后台 panic 不该影响当前响应）", got.TotalEstimate)
	}
	waitSWR(t, cached) // panic 被兜住 → goroutine 正常退出（否则进程已经没了）

	st := cached.SWRStats()
	mustSWRInvariants(t, st)
	if st.Refreshes != 1 || st.Errors != 1 {
		t.Fatalf("SWR 计数 = refreshes %d / errors %d, want 1/1（panic 必须记成后台错误）",
			st.Refreshes, st.Errors)
	}

	// 同一代际不重试：修好 panic 也只会在超过陈旧上限之后由同步重建救回来。
	cached.models.setFacetBuildHook(nil)
	again := searchWithin(t, cached, req, 3*time.Second)
	if again.TotalEstimate != 3 {
		t.Fatalf("TotalEstimate = %d, want 3（panic 之后仍在 stale 窗口内）", again.TotalEstimate)
	}
	waitSWR(t, cached)
	if st2 := cached.SWRStats(); st2.Refreshes != 1 || st2.Errors != 1 {
		t.Fatalf("panic 之后同一代际又重试了: refreshes=%d errors=%d", st2.Refreshes, st2.Errors)
	}

	clock.advance(DefaultConfig().CacheTTL * time.Duration(DefaultConfig().StaleMaxFactor))
	recovered, err := cached.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("超过陈旧上限的请求失败: %v", err)
	}
	want, err := plain.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	if !reflect.DeepEqual(recovered.Items, want.Items) || recovered.TotalEstimate != want.TotalEstimate {
		t.Fatalf("panic 之后的同步重建结果与回源不一致:\n got %+v/%d\nwant %+v/%d",
			recovered.Items, recovered.TotalEstimate, want.Items, want.TotalEstimate)
	}
}

// ---------------------------------------------------------------------------
// 单遍重建（设计稿 §13）
// ---------------------------------------------------------------------------
//
// 这一节钉住「无分面筛选时，一次重建 = ListRepresentativeIDs + FacetCountsForModels（按批，库里聚合）+ Go 合并」：
//
//   - **等价（最重要）**：同一数据集上，单遍聚合出来的 Facets/TotalEstimate/versionCount/
//     Items 与「FacetsVisible + 快照」那条路径逐字段相等（含每类型的顺序与截断）；
//   - **形状**：无筛选时不发 FacetsVisible；有筛选时发 FacetsVisible 且不发 FacetCountsForModels
//     （§13.1 的适用范围是刻意收窄的：有筛选时每个类型要看"忽略自己"的集合，无法共享一次扫描）；
//   - **退路**：单遍取标签出错 → 退回 FacetsVisible，结果不变，且记一次退路计数；
//   - **变异**：把"数代表版本"改成"数标签出现次数（整组所有版本）"→ 等价用例必须红。
//
// 为什么这些用例必须存在：单遍把"分面"从一条 SQL 变成了应用层聚合。口径一旦与适配器
// 的 SQL 分叉（数了非代表版本、漏了截断、顺序不同），表现只是"徽标数字有点怪"——
// 没有对照用例就永远发现不了。

// seedFacetLibrary 是 §13 的数据集（与 seedSnapshotLibrary 分开，因为它要覆盖 ACL）：
//
//	组 fa：fa-1.0 / fa-1.9 / fa-1.10（代表，标签 miku multi song）
//	       —— oldonly 只挂在 fa-1.0/fa-1.9 上：分面必须是 0（只数代表版本）
//	组 fb：fb-1.0 / fb-2.0（代表，标签 luka song）
//	组 fc：fc-1.0（标签 miku）/ fc-2.0（受限给 grp-other，标签 luka cliff）
//	       —— ACL 挡掉版本号更大的 fc-2.0 ⇒ 代表退回 fc-1.0，cliff 不得出现在分面里
//	未分组：solo（标签 miku）
//	完全不可见：hub（受限给 grp-other，标签 ghost song）
//
// 因此 userRegular（不在任何组）看到 4 个代表：fa-1.10 / fb-2.0 / fc-1.0 / solo。
func seedFacetLibrary(t *testing.T, ta *testApp) {
	t.Helper()
	var (
		miku = domain.Tag{ID: "tag-author-miku", Type: domain.TagAuthor, Name: "Hatsune Miku", Canonical: "hatsune miku"}
		luka = domain.Tag{ID: "tag-author-luka", Type: domain.TagAuthor, Name: "Luka", Canonical: "luka"}
		// alpha 的计数（1）低于 miku（3），但名字排在它前面：用来钉住"先按 count DESC、
		// 再按 name ASC"，而不是只按名字排。缺了它，把排序写成 name ASC 单键也能全绿。
		alpha   = domain.Tag{ID: "tag-author-alpha", Type: domain.TagAuthor, Name: "Alpha", Canonical: "alpha"}
		song    = domain.Tag{ID: "tag-work-song", Type: domain.TagWork, Name: "Song", Canonical: "song"}
		multi   = domain.Tag{ID: "tag-custom-multi", Type: domain.TagCustom, Name: "Multi", Canonical: "multi"}
		oldOnly = domain.Tag{ID: "tag-custom-oldonly", Type: domain.TagCustom, Name: "Old Only", Canonical: "old only"}
		cliff   = domain.Tag{ID: "tag-custom-cliff", Type: domain.TagCustom, Name: "Cliff", Canonical: "cliff"}
		ghost   = domain.Tag{ID: "tag-custom-ghost", Type: domain.TagCustom, Name: "Ghost", Canonical: "ghost"}
	)
	grpOther := domain.GroupID("grp-other")
	type row struct {
		id     domain.ModelID
		name   string
		group  domain.ModelGroupID
		sort   int64
		stamp  int
		tags   []domain.Tag
		hidden bool
	}
	for _, r := range []row{
		{"fa-1.0", "Fa 1.0", "grp-fa", 1_000_000, 0, []domain.Tag{miku, oldOnly}, false},
		{"fa-1.9", "Fa 1.9", "grp-fa", 1_900_000, 1, []domain.Tag{miku, oldOnly, multi}, false},
		{"fa-1.10", "Fa 1.10", "grp-fa", 10_100_000, 2, []domain.Tag{miku, multi, song}, false},
		{"fb-1.0", "Fb 1.0", "grp-fb", 1_000_000, 3, []domain.Tag{luka}, false},
		{"fb-2.0", "Fb 2.0", "grp-fb", 2_000_000, 4, []domain.Tag{luka, alpha, song}, false},
		{"fc-1.0", "Fc 1.0", "grp-fc", 1_000_000, 5, []domain.Tag{miku}, false},
		{"fc-2.0", "Fc 2.0", "grp-fc", 2_000_000, 6, []domain.Tag{luka, cliff}, true},
		{"solo", "Solo Model", "", 0, 7, []domain.Tag{miku}, false},
		{"hub", "Hidden Hub", "", 0, 8, []domain.Tag{ghost, song}, true},
	} {
		m := &fakeModel{
			id: r.id, displayName: r.name, state: domain.ModelPublished,
			groupID: r.group, versionSort: r.sort, rowVersion: 1,
			updatedAt: fixedNow.Add(time.Duration(r.stamp) * time.Minute),
			tags:      r.tags, restricted: r.hidden, allowedGroups: []domain.GroupID{grpOther},
		}
		ta.models.add(m)
	}
	ta.models.setComputeSearch()
}

// facetCountOf 返回某个分面里某标签的计数（0 表示未列出）。
func facetCountOf(counts []domain.FacetCount, id domain.TagID) int {
	for _, c := range counts {
		if c.TagID == id {
			return c.Count
		}
	}
	return 0
}

// sameItems 比较两页 Items，把"都空"视为相等（nil 与空切片是 Go 的空表示差异）。
//
// 为什么不直接用 reflect.DeepEqual：空结果下缓存路径（快照切出空窗口，Items 未赋值 → nil）
// 与整查路径（make(...,0,n) → 空切片）本来就不等，这条差异在 §13 之前就存在，
// 与本节的"分面口径"无关。用例要钉的是"有没有条目、条目是什么"，不是空切片的表示。
func sameItems(a, b []domain.ModelSummary) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// rebuildOnce 在**同一个事务、同一份数据**里跑两条分面路径，返回它们的产物：
//
//	single —— buildCaches（无分面筛选时它内部走单遍：ListRepresentativeIDs + TagsForModels + 聚合）
//	oracle —— 直接调 FacetsVisible（"FacetsVisible + 快照"那条 SQL 口径）
//
// 同一事务比较的意义：Facets/TotalEstimate/versionCount 的任何差异都只能来自实现口径，
// 不会掺进"两次请求之间数据变了"或"两个实例装配不同"这类噪声。
func rebuildOnce(t *testing.T, ta *testApp, p domain.Principal, req SearchRequest) (single, oracle domain.Facets, ids []domain.ModelID, counts []int32) {
	t.Helper()
	ctx := t.Context()
	err := ta.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := ta.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		spec, err := ta.planner.Parse(req.Query, req.Filters, req.Limit, domain.WithUngrouped(req.Ungrouped))
		if err != nil {
			return err
		}
		fac, snap, err := ta.buildCaches(ctx, tx, vis, spec, ta.clock.Now())
		if err != nil {
			return err
		}
		if snap == nil {
			t.Fatalf("buildCaches 没有产出快照（用例假设失败）")
		}
		single, ids, counts = fac.facets, snap.ids, snap.counts
		oracle, err = tx.Models().FacetsVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("rebuildOnce: %v", err)
	}
	return single, oracle, ids, counts
}

// TestFacetsOnePassMatchesFacetQuery 是 §13 最重要的用例（等价）：
//
// 同一数据集上，「单遍重建」与「FacetsVisible + 快照」两条路径的 Facets/TotalEstimate/
// versionCount/Items **逐字段相等**。覆盖：无筛选、关键词、ACL 挡掉一个版本、Ungrouped、空结果。
//
// 两个层次都断言：
//   - 同一事务里 buildCaches（单遍）vs FacetsVisible（SQL）——分面口径本身；
//   - 开缓存实例 vs 关缓存实例（SearchVisible 整查）——Items/总数/versionCount 的端到端等价。
//
// 变异自检（真的红过）：把分面计数改成"按标签出现次数（整组所有版本）"→ 见
// TestFacetsOnePassMutationCountsEveryVersion。
func TestFacetsOnePassMatchesFacetQuery(t *testing.T) {
	cases := []struct {
		name string
		req  SearchRequest
	}{
		{"无筛选", SearchRequest{Limit: 10}},
		{"关键词", SearchRequest{Query: "Solo", Limit: 10}},
		{"ACL 挡掉代表版本后（数据集固有）", SearchRequest{Limit: 10}},
		{"Ungrouped", SearchRequest{Limit: 10, Ungrouped: true}},
		{"空结果", SearchRequest{Query: "zzzz-nohit", Limit: 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cached, plain := newFacetApps(t)

			single, oracle, ids, counts := rebuildOnce(t, cached, userRegular, tc.req)
			if !reflect.DeepEqual(single, oracle) {
				t.Fatalf("单遍分面 != FacetsVisible 分面:\n single = %+v\n oracle = %+v", single, oracle)
			}
			if len(counts) != len(ids) {
				t.Fatalf("快照 counts = %d 条, want %d（与 ids 对齐）", len(counts), len(ids))
			}

			got, err := cached.Search(context.Background(), userRegular, tc.req)
			if err != nil {
				t.Fatalf("cached Search: %v", err)
			}
			want, err := plain.Search(context.Background(), userRegular, tc.req)
			if err != nil {
				t.Fatalf("plain Search: %v", err)
			}
			if !sameItems(got.Items, want.Items) {
				t.Fatalf("Items 不等:\n got %+v\nwant %+v", got.Items, want.Items)
			}
			if got.TotalEstimate != want.TotalEstimate {
				t.Fatalf("TotalEstimate = %d, want %d", got.TotalEstimate, want.TotalEstimate)
			}
			if !reflect.DeepEqual(got.Facets, want.Facets) {
				t.Fatalf("Facets 不等:\n got %+v\nwant %+v", got.Facets, want.Facets)
			}
			// versionCount 是快照 aggregates 的产物，逐行对齐（Items 的 DeepEqual 已经覆盖，
			// 这条路再显式说一次：它是"组口径"最容易掉的一列）。
			for i := range got.Items {
				if got.Items[i].VersionCount != want.Items[i].VersionCount {
					t.Fatalf("第 %d 行 %s versionCount = %d, want %d", i, got.Items[i].ID,
						got.Items[i].VersionCount, want.Items[i].VersionCount)
				}
			}
		})
	}
}

// TestFacetsOnePassCountsRepresentativeVersions 把 §4.6 的"数代表版本"口径钉死：
//
//   - oldonly 只挂在 fa-1.0/fa-1.9 上 → 分面里计数 0（根本不出现）；
//   - cliff 只挂在被 ACL 挡掉的 fc-2.0 上 → 0；
//   - ghost 挂在完全不可见的 hub 上 → 0；
//   - miku 在 3 个代表上 → 3。
//
// 这条用例独立于"两条路径相等"，因为两边一起错（都按整组/全库计数）时等价断言是绿的。
func TestFacetsOnePassCountsRepresentativeVersions(t *testing.T) {
	cached, _ := newFacetApps(t)
	single, _, ids, _ := rebuildOnce(t, cached, userRegular, SearchRequest{Limit: 10})

	if len(ids) != 4 {
		t.Fatalf("可见代表 = %v, want 4 个（fa-1.10/fb-2.0/fc-1.0/solo）", ids)
	}
	if got := facetCountOf(single.Author, "tag-author-miku"); got != 3 {
		t.Fatalf("author miku = %d, want 3（fa-1.10 + fc-1.0 + solo）: %+v", got, single.Author)
	}
	if got := facetCountOf(single.Author, "tag-author-luka"); got != 1 {
		t.Fatalf("author luka = %d, want 1（只有 fb-2.0；fc-2.0 被 ACL 挡掉）: %+v", got, single.Author)
	}
	// 顺序口径：count DESC 优先于 name ASC。alpha（1）名字最小、但 miku 有 3，
	// 所以 miku 必须排在 alpha 前面。
	if len(single.Author) != 3 || single.Author[0].TagID != "tag-author-miku" ||
		single.Author[1].TagID != "tag-author-alpha" || single.Author[2].TagID != "tag-author-luka" {
		t.Fatalf("author 顺序 = %+v, want [miku(3), alpha(1), luka(1)]（count DESC, name ASC）", single.Author)
	}
	if got := facetCountOf(single.Work, "tag-work-song"); got != 2 {
		t.Fatalf("work song = %d, want 2（fa-1.10 + fb-2.0；hub 不可见）: %+v", got, single.Work)
	}
	if got := facetCountOf(single.Custom, "tag-custom-multi"); got != 1 {
		t.Fatalf("custom multi = %d, want 1（只数代表版本 fa-1.10）: %+v", got, single.Custom)
	}
	for _, id := range []domain.TagID{"tag-custom-oldonly", "tag-custom-cliff", "tag-custom-ghost"} {
		if got := facetCountOf(single.Custom, id); got != 0 {
			t.Fatalf("custom %s = %d, want 0（非代表版本/不可见模型上的标签不进分面）: %+v",
				id, got, single.Custom)
		}
	}
}

// TestFacetsOnePassPathSelection 用**端口调用次数**钉住 §13.1 的适用范围：
//
//	无分面筛选 → tags +1、facets 0（单遍）；有分面筛选 → tags 0、facets +1（分类型查询）。
//
// 为什么必须是形状断言：两条路径的**结果**在多数数据上完全相同（这正是等价用例要的），
// 只有"发了哪条 SQL"能区分"单遍只在不带筛选时启用"。
func TestFacetsOnePassPathSelection(t *testing.T) {
	t.Run("无筛选走单遍", func(t *testing.T) {
		ta := newTestApp(t)
		seedFacetLibrary(t, ta)
		if _, err := ta.Search(context.Background(), userRegular, SearchRequest{Limit: 10}); err != nil {
			t.Fatalf("Search: %v", err)
		}
		if got := ta.models.facetCountsCallCount(); got != 1 {
			t.Fatalf("FacetCountsForModels 次数 = %d, want 1（无筛选 → 单遍）", got)
		}
		if got := ta.models.facetsCallCount(); got != 0 {
			t.Fatalf("FacetsVisible 次数 = %d, want 0（无筛选时不许再扫一遍可见集）", got)
		}
	})

	t.Run("有筛选仍走 FacetsVisible", func(t *testing.T) {
		ta := newTestApp(t)
		seedFacetLibrary(t, ta)
		req := SearchRequest{Limit: 10, Filters: domain.Filters{Author: []domain.TagID{"tag-author-miku"}}}
		if _, err := ta.Search(context.Background(), userRegular, req); err != nil {
			t.Fatalf("Search: %v", err)
		}
		if got := ta.models.facetCountsCallCount(); got != 0 {
			t.Fatalf("FacetCountsForModels 次数 = %d, want 0（有筛选时每个类型要看忽略自己的集合，不能共享一次扫描）", got)
		}
		if got := ta.models.facetsCallCount(); got != 1 {
			t.Fatalf("FacetsVisible 次数 = %d, want 1", got)
		}
	})
}

// TestFacetsOnePassFallsBackToFacetQuery 钉住 §13.4 的退路：
//
// 单遍聚合失败 → 退回 FacetsVisible，结果与不注入错误时**逐字段相等**，
// 且退路计数 +1（生产上同时打一条 Warn，避免"单遍静默失效、性能白给"）。
func TestFacetsOnePassFallsBackToFacetQuery(t *testing.T) {
	errInjected := errors.New("onepass: injected tags failure")

	cached, _ := newFacetApps(t)
	single, oracle, _, _ := rebuildOnce(t, cached, userRegular, SearchRequest{Limit: 10})
	if !reflect.DeepEqual(single, oracle) {
		t.Fatalf("用例前置失败：未注入时两条路径已经不等: %+v vs %+v", single, oracle)
	}

	ta := newTestApp(t)
	seedFacetLibrary(t, ta)
	ta.models.setFacetCountsErr(errInjected)

	got, err := ta.Search(context.Background(), userRegular, SearchRequest{Limit: 10})
	if err != nil {
		t.Fatalf("退路路径的检索失败（分面是可选加速，出错不该冒泡）: %v", err)
	}
	if !reflect.DeepEqual(got.Facets, single) {
		t.Fatalf("退路分面 = %+v, want %+v（必须与单遍/未注入时逐字段相等）", got.Facets, single)
	}
	if got.TotalEstimate != 4 || len(got.Items) != 4 {
		t.Fatalf("退路结果 = %d 条/总数 %d, want 4/4", len(got.Items), got.TotalEstimate)
	}
	if n := ta.models.facetCountsCallCount(); n != 1 {
		t.Fatalf("FacetCountsForModels 次数 = %d, want 1（先试单遍再退路）", n)
	}
	if n := ta.models.facetsCallCount(); n != 1 {
		t.Fatalf("FacetsVisible 次数 = %d, want 1（退路必须补一次分面查询）", n)
	}
	if n := ta.flight.facetFallbackCount(); n != 1 {
		t.Fatalf("facetFallbacks = %d, want 1（退路要可观测：日志之外还有计数）", n)
	}
}

// TestFacetsOnePassMutationCountsEveryVersion 是等价用例的**变异自检**：
//
// 让 FacetCountsForModels 按整组所有版本计数（= 按标签出现次数计数、不去重到版本），
// 单遍分面必须**不再等于** FacetsVisible 的分面，且差异正好落在"只挂在非代表版本上的
// 标签"上（oldonly：正确 0，变异后 2）。
//
// 这条用例的存在意义：它证明上面那条等价用例真的能发现"口径从代表版本退化成版本"这种
// 最容易犯的错，而不是两边共用同一段代码的自说自话。
func TestFacetsOnePassMutationCountsEveryVersion(t *testing.T) {
	ta := newTestApp(t)
	seedFacetLibrary(t, ta)
	ta.models.setCountsWholeGroup(true)

	single, oracle, _, _ := rebuildOnce(t, ta, userRegular, SearchRequest{Limit: 10})
	if reflect.DeepEqual(single, oracle) {
		t.Fatalf("变异没有被发现：单遍分面与 FacetsVisible 仍然相等（等价用例没有牙）:\n%+v", single)
	}
	if got, want := facetCountOf(single.Custom, "tag-custom-oldonly"), 2; got != want {
		t.Fatalf("变异后 oldonly = %d, want %d（fa-1.0 + fa-1.9 两个非代表版本）", got, want)
	}
	if got := facetCountOf(oracle.Custom, "tag-custom-oldonly"); got != 0 {
		t.Fatalf("FacetsVisible 的 oldonly = %d, want 0（对照组必须仍是代表版本口径）", got)
	}
	if got, want := facetCountOf(single.Author, "tag-author-miku"), 5; got != want {
		t.Fatalf("变异后 author miku = %d, want %d（整组 3 + fc-1.0 + solo）", got, want)
	}
}

// newFacetApps 造一对数据相同的实例（开缓存 / 关缓存），都带 §13 的 ACL 数据集。
func newFacetApps(t *testing.T) (cached, plain *testApp) {
	t.Helper()
	cached = newTestApp(t)
	seedFacetLibrary(t, cached)

	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	plain = newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedFacetLibrary(t, plain)
	return cached, plain
}

// TestMergeFacetCountsSumsAcrossBatches 钉住 §13.2 第 3 步的"跨批**累加**"：
//
// 同一个 tag_id 在不同批里各有一段计数（数据库按批 GROUP BY），合并时必须相加。
// 写成"后一批覆盖前一批"会把计数压成最后一批的数——**单批数据集完全看不出来**
// （小库与假件的小数据集都只有一批），所以这条用纯函数直接喂两批。
//
// 变异自检：把 MergeFacetCounts 里的 `a.count += c.Count` 改成 `a.count = c.Count`
// → 下面的 5/3/2 会变成 3/3/2，立刻红。
func TestMergeFacetCountsSumsAcrossBatches(t *testing.T) {
	batches := [][]domain.FacetCount{
		{
			{TagID: "tag-shared", Type: domain.TagCustom, Name: "Shared", Count: 2},
			{TagID: "tag-only-first", Type: domain.TagCustom, Name: "Only First", Count: 3},
		},
		{
			{TagID: "tag-shared", Type: domain.TagCustom, Name: "Shared", Count: 3},
		},
	}
	got := MergeFacetCounts(batches)
	if c := facetCountOf(got.Custom, "tag-shared"); c != 5 {
		t.Fatalf("tag-shared = %d, want 5（两批 2+3 必须相加，不能覆盖）", c)
	}
	if c := facetCountOf(got.Custom, "tag-only-first"); c != 3 {
		t.Fatalf("tag-only-first = %d, want 3（只出现在第一批）", c)
	}
	// 顺序：count DESC（shared 5 > only-first 3）。
	if len(got.Custom) != 2 || got.Custom[0].TagID != "tag-shared" {
		t.Fatalf("custom 顺序 = %+v, want [tag-shared(5), tag-only-first(3)]", got.Custom)
	}
}

// TestFacetsOnePassAcrossMultipleBatches 是"跨批相加"的端到端用例：
// 1200 个代表远超适配器内部的批大小（1000），同一个标签跨批出现时计数必须相加
// （bulk 在 1000+200 两批里都有 ⇒ 1200；若覆盖则只剩 200）。
//
// 2026-11-30 起分批**下沉到适配器**（ports.go 契约）：app 层每次重建只调用一次
// FacetCountsForModels，切批/并行/跨批相加都在适配器里。因此这里断言的是
// "app 只发一次调用"，跨批相加的正确性由适配器自己的用例（两个后端各一份）钉住——
// 本用例仍保留 1200 个代表，因为它是"app 不能自己再切一遍"的回归防线。
func TestFacetsOnePassAcrossMultipleBatches(t *testing.T) {
	const n = 1200
	cached, plain := newBulkApps(t, n)

	req := SearchRequest{Limit: 10}
	single, oracle, ids, _ := rebuildOnce(t, cached, userRegular, req)
	if len(ids) != n {
		t.Fatalf("代表版本 = %d, want %d", len(ids), n)
	}
	if !reflect.DeepEqual(single, oracle) {
		t.Fatalf("跨批单遍分面 != FacetsVisible 分面:\n single = %+v\n oracle = %+v", single, oracle)
	}
	if got := cached.models.facetCountsCallCount(); got != 1 {
		t.Fatalf("单遍聚合调用次数 = %d, want 1（%d 个代表整份交给适配器切批，app 不再自己切）",
			got, n)
	}
	if c := facetCountOf(single.Custom, "tag-bulk"); c != n {
		t.Fatalf("tag-bulk = %d, want %d（跨批必须相加）", c, n)
	}
	if c := facetCountOf(single.Custom, "tag-even"); c != n/2 {
		t.Fatalf("tag-even = %d, want %d（偶数下标）", c, n/2)
	}

	got, err := cached.Search(context.Background(), userRegular, req)
	if err != nil {
		t.Fatalf("cached Search: %v", err)
	}
	want, err := plain.Search(context.Background(), userRegular, req)
	if err != nil {
		t.Fatalf("plain Search: %v", err)
	}
	if got.TotalEstimate != want.TotalEstimate || !sameItems(got.Items, want.Items) ||
		!reflect.DeepEqual(got.Facets, want.Facets) {
		t.Fatalf("跨批重建与回源不一致:\n got %+v/%d\nwant %+v/%d",
			got.Facets, got.TotalEstimate, want.Facets, want.TotalEstimate)
	}
}

// seedBulkLibrary 造 n 个未分组模型（每个都是一个代表），标签规则：
//
//	tag-bulk：全部模型都挂（跨批计数 = n）
//	tag-even：偶数下标挂（= n/2）
//	tag-first：只有第一个挂（= 1）
//
// updated_at 按下标递减，保证顺序唯一（游标/快照不依赖并列）。
func seedBulkLibrary(t *testing.T, ta *testApp, n int) {
	t.Helper()
	bulk := domain.Tag{ID: "tag-bulk", Type: domain.TagCustom, Name: "Bulk", Canonical: "bulk"}
	even := domain.Tag{ID: "tag-even", Type: domain.TagCustom, Name: "Even", Canonical: "even"}
	first := domain.Tag{ID: "tag-first", Type: domain.TagCustom, Name: "First", Canonical: "first"}
	for i := 0; i < n; i++ {
		tags := []domain.Tag{bulk}
		if i%2 == 0 {
			tags = append(tags, even)
		}
		if i == 0 {
			tags = append(tags, first)
		}
		ta.models.add(&fakeModel{
			id: domain.ModelID(fmt.Sprintf("bulk-%05d", i)), displayName: fmt.Sprintf("Bulk %05d", i),
			state: domain.ModelPublished, rowVersion: 1,
			updatedAt: fixedNow.Add(-time.Duration(i) * time.Minute),
			tags:      tags,
		})
	}
	ta.models.setComputeSearch()
}

// newBulkApps 造一对数据相同的实例（开缓存 / 关缓存），都带 n 个模型的分批数据集。
func newBulkApps(t *testing.T, n int) (cached, plain *testApp) {
	t.Helper()
	cached = newTestApp(t)
	seedBulkLibrary(t, cached, n)

	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	plain = newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	seedBulkLibrary(t, plain, n)
	return cached, plain
}
