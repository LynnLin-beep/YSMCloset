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
func seedSnapshotLibrary(t *testing.T, ta *testApp) {
	t.Helper()
	rows := []struct {
		id    domain.ModelID
		name  string
		group domain.ModelGroupID
		sort  int64
		stamp int
	}{
		{"a-1.0", "A 1.0", "grp-a", 1_000_000, 0},
		{"a-1.9", "A 1.9", "grp-a", 1_900_000, 1},
		{"a-1.10", "A 1.10", "grp-a", 10_100_000, 2},
		{"b-1.0", "B 1.0", "grp-b", 1_000_000, 3},
		{"b-2.0", "B 2.0", "grp-b", 2_000_000, 4},
		{"solo", "Solo", "", 0, 5},
	}
	for _, r := range rows {
		ta.models.add(&fakeModel{
			id: r.id, displayName: r.name, state: domain.ModelPublished,
			groupID: r.group, versionSort: r.sort, rowVersion: 1,
			updatedAt: fixedNow.Add(time.Duration(r.stamp) * time.Minute),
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
	// 未命中路径 = 快照(1) + 分面(1) + 回表(1)，**零次整查**。
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（miss 也走快照出页，不重复收敛/排序）", got)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1", got)
	}
	if got := cached.models.facetsCallCount(); got != 1 {
		t.Fatalf("分面查询次数 = %d, want 1（miss 时它本来就要算一次）", got)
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
	if got := cached.models.facetsCallCount(); got != 1 {
		t.Fatalf("分面查询次数 = %d, want 1（命中不许再算分面）", got)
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

// TestSearchCacheTTLExpiryThroughApp 从用例层验证 TTL：到期前命中（不整查）、到期后回源。
func TestSearchCacheTTLExpiryThroughApp(t *testing.T) {
	clock := newMutableClock()
	cached := newTestAppDeps(t, clock, DefaultConfig(), func(*fakeAuthorizer) {})
	seedSnapshotLibrary(t, cached)
	ctx := t.Context()
	req := SearchRequest{Limit: 10}

	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#1: %v", err)
	}
	clock.advance(DefaultConfig().CacheTTL / 2)
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#2: %v", err)
	}
	if got := cached.models.repCallCount(); got != 1 {
		t.Fatalf("快照构建次数 = %d, want 1（TTL 未到期应命中）", got)
	}
	if got := cached.models.byIDsCallCount(); got != 2 {
		t.Fatalf("ByIDs 次数 = %d, want 2（miss 一次 + 命中一次）", got)
	}

	clock.advance(DefaultConfig().CacheTTL)
	if _, err := cached.Search(ctx, userRegular, req); err != nil {
		t.Fatalf("Search#3: %v", err)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（TTL 到期必须重建快照）", got)
	}
	if got := cached.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0（TTL 到期只需重建快照，不必整查）", got)
	}
	if got := cached.models.repCallCount(); got != 2 {
		t.Fatalf("快照构建次数 = %d, want 2（过期快照必须重建）", got)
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
	if got := ta.models.facetsCallCount(); got != 1 {
		t.Fatalf("分面查询次数 = %d, want 1（同键首批并发只算一次）", got)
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

// TestIDSnapshotByteBudget 是 §11.5 的内存项：默认预算（16 MiB）必须**真装得下**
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
	if got := ta.models.facetsCallCount(); got != 1 {
		t.Fatalf("分面查询次数 = %d, want 1（命中不该再算分面）", got)
	}
	if got := ta.models.searchCallCount(); got != 0 {
		t.Fatalf("整查次数 = %d, want 0", got)
	}
}
