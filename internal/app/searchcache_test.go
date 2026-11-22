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
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/search"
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

// TestSearchCacheTTLExpiry 钉住 TTL：到期前命中、到期即回源且条目被删除。
func TestSearchCacheTTLExpiry(t *testing.T) {
	cfg := DefaultConfig() // 默认 TTL = 30 s
	c := newSearchCache(cfg)
	key := searchCacheKeyFor(baseVis(), baseSpec(t))
	start := fixedNow
	c.store(key, facetSnapshot{total: 3, storedAt: start})

	if snap, ok := c.lookup(key, start.Add(cfg.CacheTTL-time.Millisecond)); !ok || snap.total != 3 {
		t.Fatalf("到期前应命中: ok=%v total=%d", ok, snap.total)
	}
	if _, ok := c.lookup(key, start.Add(cfg.CacheTTL)); ok {
		t.Fatalf("到期后仍命中：TTL = %v，过了就必须回源", cfg.CacheTTL)
	}
	// 过期条目当场删除（不是留着占容量）。
	if _, ok := c.lookup(key, start.Add(cfg.CacheTTL+time.Second)); ok {
		t.Fatalf("过期条目未被删除")
	}
	hits, misses, _, _ := c.stats()
	if hits != 1 || misses != 2 {
		t.Fatalf("hits/misses = %d/%d, want 1/2", hits, misses)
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
	if _, ok := c.lookup(k1, fixedNow); !ok {
		t.Fatalf("k1 应命中")
	}
	c.store(k3, facetSnapshot{total: 1, storedAt: fixedNow})

	if _, ok := c.lookup(k1, fixedNow); !ok {
		t.Fatalf("k1 被淘汰：LRU 应淘汰最久未用的 k2")
	}
	if _, ok := c.lookup(k2, fixedNow); ok {
		t.Fatalf("k2 仍在缓存：容量 2 已写入第三个键")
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
	if _, ok := c.lookup(searchCacheKey{9}, fixedNow); ok {
		t.Fatalf("单条超预算的快照被缓存了")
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

// searchFixtureResult 是一份"有实在数字"的检索结果：分面与总数都非零，
// 命中回填才看得出真假（全零的话"用缓存"与"没用缓存"结果一样）。
func searchFixtureResult(spec domain.SearchSpec) *domain.SearchResult {
	if spec.SkipFacets || spec.SkipTotal {
		// 适配器契约：跳过就是零值（列表本身照常返回）。
		return &domain.SearchResult{Items: []domain.ModelSummary{{ID: "mdl-list"}}}
	}
	return &domain.SearchResult{
		Items:         []domain.ModelSummary{{ID: "mdl-list"}},
		TotalEstimate: 42,
		Facets: domain.Facets{
			Author: []domain.FacetCount{{TagID: "tag-a", Type: domain.TagAuthor, Name: "A", Count: 9}},
			Work:   []domain.FacetCount{{TagID: "tag-w", Type: domain.TagWork, Name: "W", Count: 4}},
		},
	}
}

// TestSearchCacheHitSkipsAggregates 是缓存的核心行为断言：
//
//	第一次 → 整查（不回填标志）；第二次同一请求 → **只查列表**，分面与总数来自快照。
//
// 变异自检：把 searchListOnly 里的 SkipFacets/SkipTotal 去掉，本用例立刻红
// （第二次调用会看到完整的 spec，等于"命中仍整查"，缓存一分钱都没省）。
func TestSearchCacheHitSkipsAggregates(t *testing.T) {
	ta := newTestApp(t)
	ta.models.setSearchMake(searchFixtureResult)
	ctx := t.Context()
	req := SearchRequest{Query: "miku", Limit: 10}

	first, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	if got := ta.models.searchCallCount(); got != 1 {
		t.Fatalf("回源次数 = %d, want 1", got)
	}
	spec0, _ := ta.models.searchSpecAt(0)
	if spec0.SkipFacets || spec0.SkipTotal {
		t.Fatalf("未命中的回源不应带跳过标志: %+v", spec0)
	}
	if first.TotalEstimate != 42 || len(first.Facets.Author) != 1 {
		t.Fatalf("第一次结果不完整: total=%d facets=%+v", first.TotalEstimate, first.Facets)
	}

	second, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := ta.models.searchCallCount(); got != 2 {
		t.Fatalf("回源次数 = %d, want 2（命中仍然要查列表，只是不查聚合）", got)
	}
	spec1, _ := ta.models.searchSpecAt(1)
	if !spec1.SkipFacets || !spec1.SkipTotal {
		t.Fatalf("命中路径必须置跳过标志（否则分面/计数照发）: %+v", spec1)
	}
	// 结果仍然完整：分面与总数由快照回填（适配器这两项返回的是零值）。
	if second.TotalEstimate != first.TotalEstimate {
		t.Fatalf("TotalEstimate = %d, want %d（命中必须回填快照）", second.TotalEstimate, first.TotalEstimate)
	}
	if !reflect.DeepEqual(second.Facets, first.Facets) {
		t.Fatalf("Facets = %+v, want %+v（命中必须回填快照）", second.Facets, first.Facets)
	}
	if len(second.Items) == 0 {
		t.Fatalf("命中路径丢了 Items：列表必须实时查")
	}

	hits, misses, evictions, bytes := ta.CacheStats()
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

// TestSearchCacheNeverCachesItems 是**安全不变量**用例（设计稿 §10.1）：
// 命中时总数可以是旧的，但 Items 必须是这一次查询的结果。
//
// 怎么让它有牙：假件每次调用都返回**不同**的 Items（带自增序号）。若实现把 Items
// 一起缓存（或命中时直接返回缓存里的结果），两次拿到的 ID 会相同 → 红。
func TestSearchCacheNeverCachesItems(t *testing.T) {
	ta := newTestApp(t)
	var seq int64
	ta.models.setSearchMake(func(spec domain.SearchSpec) *domain.SearchResult {
		n := atomic.AddInt64(&seq, 1)
		return &domain.SearchResult{
			Items:         []domain.ModelSummary{{ID: domain.ModelID(fmt.Sprintf("mdl-%d", n))}},
			TotalEstimate: 7,
		}
	})
	ctx := t.Context()
	req := SearchRequest{Query: "", Limit: 10}

	first, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	// 第二次查询前"改数据"：假件的序号自增本身就代表"两次请求之间数据变了"。
	second, err := ta.Search(ctx, userRegular, req)
	if err != nil {
		t.Fatalf("Search#2: %v", err)
	}

	if len(first.Items) != 1 || len(second.Items) != 1 {
		t.Fatalf("items = %d/%d, want 1/1", len(first.Items), len(second.Items))
	}
	if first.Items[0].ID == second.Items[0].ID {
		t.Fatalf("两次请求拿到同一条 Items(%s)：Items 被缓存了（设计稿 §10.1 明确禁止）",
			first.Items[0].ID)
	}
	if second.Items[0].ID != "mdl-2" {
		t.Fatalf("第二次 Items = %s, want mdl-2（必须来自当次查询）", second.Items[0].ID)
	}
	// 总数可以来自快照（第一次的 7），这正是不变量允许的"偏旧"范围。
	if second.TotalEstimate != 7 {
		t.Fatalf("TotalEstimate = %d, want 7（来自快照）", second.TotalEstimate)
	}
}

// TestSearchCacheTTLExpiryThroughApp 从用例层验证 TTL：过期后回源、没过期时命中。
func TestSearchCacheTTLExpiryThroughApp(t *testing.T) {
	clock := newMutableClock()
	ta := newTestAppDeps(t, clock, DefaultConfig(), func(*fakeAuthorizer) {})
	ta.models.setSearchMake(searchFixtureResult)
	ctx := t.Context()
	req := SearchRequest{Query: "miku", Limit: 10}

	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	clock.advance(DefaultConfig().CacheTTL / 2)
	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := ta.models.searchCallCount(); got != 2 {
		t.Fatalf("回源次数 = %d, want 2（第二次应命中）", got)
	}
	spec1, _ := ta.models.searchSpecAt(1)
	if !spec1.SkipFacets {
		t.Fatalf("TTL 未到期却回源了: %+v", spec1)
	}

	clock.advance(DefaultConfig().CacheTTL)
	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	if got := ta.models.searchCallCount(); got != 3 {
		t.Fatalf("回源次数 = %d, want 3（TTL 到期必须回源）", got)
	}
	spec2, _ := ta.models.searchSpecAt(2)
	if spec2.SkipFacets || spec2.SkipTotal {
		t.Fatalf("TTL 到期后的回源不该带跳过标志: %+v", spec2)
	}
}

// TestSearchCacheEpochBumpMisses 钉住"代次进键"：目录/策略代次一变，旧快照不再被用。
func TestSearchCacheEpochBumpMisses(t *testing.T) {
	ta := newTestApp(t)
	ta.models.setSearchMake(searchFixtureResult)
	ctx := t.Context()
	req := SearchRequest{Query: "miku", Limit: 10}

	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	// 标签/组/发布变化 → catalogEpoch++
	if err := ta.settings.BumpCatalog(ctx, fixedNow); err != nil {
		t.Fatalf("BumpCatalog: %v", err)
	}
	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	spec1, _ := ta.models.searchSpecAt(1)
	if spec1.SkipFacets || spec1.SkipTotal {
		t.Fatalf("catalogEpoch 变化后仍是命中（缓存偏旧）: %+v", spec1)
	}

	// 策略/成员变化 → policyEpoch++
	if err := ta.settings.BumpPolicy(ctx, fixedNow); err != nil {
		t.Fatalf("BumpPolicy: %v", err)
	}
	if _, err := ta.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	spec2, _ := ta.models.searchSpecAt(2)
	if spec2.SkipFacets || spec2.SkipTotal {
		t.Fatalf("policyEpoch 变化后仍是命中: %+v", spec2)
	}
}

// TestSearchCacheSharesAcrossUsersOfSameGroups 钉住"可见性签名不含 userID"：
// 同组用户共用一份快照（否则命中率被用户数整除）。
func TestSearchCacheSharesAcrossUsersOfSameGroups(t *testing.T) {
	ta := newTestApp(t)
	ta.models.setSearchMake(searchFixtureResult)
	ctx := t.Context()
	req := SearchRequest{Query: "miku", Limit: 10}

	u1 := domain.Principal{UserID: "usr-1", Username: "u1", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-1"}}
	u2 := domain.Principal{UserID: "usr-2", Username: "u2", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-1"}}
	u3 := domain.Principal{UserID: "usr-3", Username: "u3", Role: domain.RoleViewer, Active: true,
		Groups: []domain.GroupID{"g-2"}}

	for _, p := range []domain.Principal{u1, u2, u3} {
		if _, err := ta.Search(ctx, p, req); err != nil {
			t.Fatalf("Search(%s): %v", p.UserID, err)
		}
	}
	// 三次请求 = u1 整查 + u2 只查列表（同组命中）+ u3 整查（换组开新份）。
	if got := ta.models.searchCallCount(); got != 3 {
		t.Fatalf("回源次数 = %d, want 3（同组共享一份；换组必须新开一份；命中仍要查列表）", got)
	}
	spec1, _ := ta.models.searchSpecAt(1)
	if !spec1.SkipFacets {
		t.Fatalf("同组用户没有共享快照: %+v", spec1)
	}
	spec2, _ := ta.models.searchSpecAt(2)
	if spec2.SkipFacets {
		t.Fatalf("不同组的用户命中了同一份快照（可见集不同，串味）: %+v", spec2)
	}
}

// TestSearchCacheDisabledAlwaysQueries 钉住开关：关掉缓存时每次请求都整查，
// 且统计保持全零（没有缓存对象，不该假装有 miss 在发生）。
func TestSearchCacheDisabledAlwaysQueries(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CacheDisabled = true
	ta := newTestAppDeps(t, fixedClock{}, cfg, func(*fakeAuthorizer) {})
	ta.models.setSearchMake(searchFixtureResult)
	ctx := t.Context()
	req := SearchRequest{Query: "miku", Limit: 10}

	for i := 0; i < 3; i++ {
		if _, err := ta.Search(ctx, userRegular, req); err != nil {
			t.Fatalf("Search#%d: %v", i+1, err)
		}
	}
	if got := ta.models.searchCallCount(); got != 3 {
		t.Fatalf("回源次数 = %d, want 3（缓存关闭时每次都整查）", got)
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

// TestSearchCacheSingleflight 钉住 §10.5 的单飞：10 个并发同键请求只回源 1 次。
//
// 断言的两半缺一不可：
//   - 只有 **1 次**不带跳过标志的调用（= 只有一次整查）；
//   - 其余 9 次都是"只查列表"（命中或等到了别人的回源），且各自拿到**不同**的 Items。
//
// 怎么制造重叠：领头者进入回源后被 hook 卡住，等其余请求都走到等待点再放行。
// 若没有单飞，10 个请求会各自整查一次 → full 调用数变成 10，用例立红。
func TestSearchCacheSingleflight(t *testing.T) {
	ta := newTestApp(t)
	var seq int64
	ta.models.setSearchMake(func(spec domain.SearchSpec) *domain.SearchResult {
		n := atomic.AddInt64(&seq, 1)
		return &domain.SearchResult{
			Items:         []domain.ModelSummary{{ID: domain.ModelID(fmt.Sprintf("mdl-%d", n))}},
			TotalEstimate: 42,
			Facets: domain.Facets{
				Author: []domain.FacetCount{{TagID: "tag-a", Type: domain.TagAuthor, Name: "A", Count: 9}},
			},
		}
	})

	var (
		leaderIn = make(chan struct{})
		release  = make(chan struct{})
		once     sync.Once
	)
	ta.models.setSearchHook(func(spec domain.SearchSpec) {
		if !spec.SkipFacets { // 领头者的整查
			once.Do(func() { close(leaderIn) })
			<-release
		}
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
				SearchRequest{Query: "miku", Limit: 10})
		}(i)
	}

	<-leaderIn
	// 领头者已经卡在回源里：给其余 9 个请求时间走到等待点（解析 + 可见集解析都是纯内存）。
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	full, listOnly := 0, 0
	seen := map[domain.ModelID]bool{}
	for i := 0; i < ta.models.searchCallCount(); i++ {
		spec, _ := ta.models.searchSpecAt(i)
		switch {
		case !spec.SkipFacets && !spec.SkipTotal:
			full++
		case spec.SkipFacets && spec.SkipTotal:
			listOnly++
		default:
			t.Fatalf("第 %d 次调用只置了一个跳过标志: %+v", i, spec)
		}
	}
	if full != 1 {
		t.Fatalf("整查次数 = %d, want 1（单飞失效：%d 个并发请求各整查了一遍）", full, n)
	}
	if listOnly != n-1 {
		t.Fatalf("只查列表的次数 = %d, want %d", listOnly, n-1)
	}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("第 %d 个请求失败: %v", i, errs[i])
		}
		if len(results[i].Items) != 1 {
			t.Fatalf("第 %d 个请求 items = %d, want 1", i, len(results[i].Items))
		}
		if results[i].TotalEstimate != 42 {
			t.Fatalf("第 %d 个请求 TotalEstimate = %d, want 42（所有等待者共享同一次回源）",
				i, results[i].TotalEstimate)
		}
		id := results[i].Items[0].ID
		if seen[id] {
			t.Fatalf("Items %s 在两个请求里重复：Items 被跨请求共享了", id)
		}
		seen[id] = true
	}
	// hits/misses 的口径：misses 是"进来时缓存里没有这个键"（等待者与领头者都算），
	// hits 只是"进来时已经有快照"。10 个请求同时到 ⇒ 10 次 miss、0 次 hit；
	// 命中率要靠后续请求才体现（单飞省的是**回源**，不是 miss 计数）。
	if hits, misses, _, _ := ta.CacheStats(); hits != 0 || misses != n {
		t.Fatalf("hits/misses = %d/%d, want 0/%d", hits, misses, n)
	}
}
