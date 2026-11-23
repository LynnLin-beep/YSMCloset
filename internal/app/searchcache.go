package app

// 本文件是检索的两层缓存：
//
//   - 「分面 + 总数」缓存（设计稿 §10，方案 A）；
//   - 「有序代表 id 列表」快照（设计稿 §11，方案 B）。
//
// 两者的分工：
//
//	§10 缓存聚合（总数/分面）——命中时省掉 5 条分面查询与窗口计数；
//	§11 缓存 id 序列  ——命中时连列表那一遍也不扫（不再 GROUP BY、不再排序），
//	                     只按 51 个 id 回表。
//
// 安全不变量（§10.1、§11.1，最重要的一条）：**绝不缓存 Items，也绝不缓存行**。
// 快照里只有 id、每行 versionCount 与排序键；命中路径用 ByIDs 按 id 取回整行，
// 且**仍带完整可见性谓词**。因此缓存失效最多让"共 N 个"与排列顺序短暂偏旧，
// **不可能多给或少给一条模型**，也不会越过 ACL——即便代次因为漏 bump 而不可信（§11.2 第 4 步
// 的行数校验会把这种快照当场删掉并回源）。

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"sort"
	"sync"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 缓存的默认参数（设计稿 §10.3、§11.1）。
const (
	// defaultCacheTTL 是兜底有效期：代次漏 bump 的路径最多偏旧 30 s。
	defaultCacheTTL = 30 * time.Second
	// defaultCacheEntries 是分面/总数 LRU 的条数上限（512 条键，够覆盖"几十个筛选组合 × 若干组集合"）。
	defaultCacheEntries = 512
	// defaultCacheMaxBytes 是分面/总数 LRU 的字节预算（32 MiB）。分面每类最多 200 条，
	// 单份快照通常几 KB；32 MiB 能装下几百份仍留足余量，又不会让缓存变成内存黑洞。
	defaultCacheMaxBytes int64 = 32 << 20
	// defaultIDSnapshotEntries 是代表 id 快照的条数上限（8 份，§11.1）。
	// 快照按"可见集签名 + 筛选组合"分键，热门浏览通常只有个位数组合。
	defaultIDSnapshotEntries = 8
	// defaultIDSnapshotMaxBytes 是代表 id 快照的字节预算（32 MiB，§11.1）。
	//
	// 实测口径（round22 追加测量，50k 库 / 25k 组、26 字符 id）：
	//   - **收敛**（默认）一份 25k 组 ≈ 1.00 MiB，8 份 ≈ 7.8 MiB；
	//   - **逐版本**（?grouped=false）一份 ≈ 1.90 MiB —— 行数翻倍（50k 行），8 份 ≈ 15.9 MiB，
	//     正好是旧默认值 16 MiB 的 99%。
	//
	// 所以 16 MiB 对"逐版本热组合"等于**没有余量**：多一个热键、或多出几百条模型，
	// 就会开始互相淘汰，把 §11 的命中率打回 §10 的水位。32 MiB 下逐版本 8 份只占 48%，
	// 收敛形态 8 份占 24%；预算是**上限**而不是预分配，空闲时不占实际内存。
	// 装不下的库/组合数照样按 LRU 淘汰，淘汰后退回 §10，不会给出错误结果。
	// 更大规模（>30k 组）或更多热门组合请调 YMM_ID_SNAPSHOT_MAX_BYTES。
	defaultIDSnapshotMaxBytes int64 = 32 << 20
	// swrRefreshTimeout 是后台刷新（§12.2）的硬超时：见 refreshInBackground 的注释。
	//
	// 30 s 与默认 TTL 同量级：一次正常重建在 50k 上 ≈ 0.4 s，30 s 已经远超"慢"的范畴，
	// 而它同时是"后台 goroutine 最长生命周期"与"卡住时归还单飞登记"的上界。
	swrRefreshTimeout = 30 * time.Second
)

// searchCacheKey 是缓存键：sha256 摘要定长、可直接做 map 键，也不泄露组/用户 ID。
type searchCacheKey [sha256.Size]byte

// facetSnapshot 是 §10 的缓存内容：**只有**总数与分面（+ 生成时间），没有 Items（§10.1）。
//
// 字段未导出 + 只在包内使用：缓存不对外暴露，任何"顺手把 Items 塞进来"的改动
// 都得先改这个类型，评审能看见。
type facetSnapshot struct {
	total    int
	facets   domain.Facets
	storedAt time.Time
}

// idSnapshot 是 §11 的缓存内容：有序代表 id 列表 + 每行可见版本数 + 排序键。
//
// 三个切片一一对齐（同一份可见集、同一次聚合算出）。micros 是排序键（Unix 微秒）：
// 它让"按游标定位"能在内存里用与 SQL keyset **完全一样**的谓词完成（见 locate），
// 而不是依赖游标里那个可能已失效的 offset 提示。
type idSnapshot struct {
	ids      []domain.ModelID
	counts   []int32
	micros   []int64
	storedAt time.Time
}

// locate 返回"严格排在游标之后"的第一行下标（= 续页起点）。
//
// 语义与持久层逐字相同：
//
//	WHERE updated_at < ? OR (updated_at = ? AND id > ?)
//
// 因此"游标那一行已经不在快照里"不是失效，而是与回源路径一样的正常分页——两条路径
// 对同一个游标必须给出同一页（§11.5 "游标越界 → 与未命中路径相同行为"）。
//
// 先试游标自带的 offset 提示（快路），并用 (updatedAt, id) 双重核对：提示只在"同一份
// 快照"内有效，快照被重建/淘汰后下标就失去意义，把它当权威会让一次缓存淘汰变成一串错页。
func (s *idSnapshot) locate(after *domain.CursorPosition) int {
	if after == nil {
		return 0
	}
	if h := after.Offset; h >= 0 && h < len(s.ids) &&
		s.ids[h] == after.ModelID && s.micros[h] == after.UpdatedAtMicro {
		return h + 1
	}
	// 慢路：有序定位。25k 组的二分 ≈ 15 次比较，只在"提示缺失/失效"时才走。
	return sort.Search(len(s.ids), func(i int) bool {
		return s.micros[i] < after.UpdatedAtMicro ||
			(s.micros[i] == after.UpdatedAtMicro && s.ids[i] > after.ModelID)
	})
}

// sizeOf 估算一份快照占用的字节数（供 LRU 字节预算）。
//
// 估算口径与 snapshotBytes 同一条理由：预算是容量上限而不是内存审计，估算刻意**偏保守**
// （宁可多算）。这里按"字符串头 + 两个数值列 + id 字节数"算，25k 组 26 字符的 id
// 实测约 1.3 MiB（报告里有实测值）。
func (s idSnapshot) sizeOf() int64 {
	const perID = 16 + 4 + 8 // ModelID 字符串头 + int32 + int64
	n := int64(96)           // 快照自身（三个切片头 + 时间）
	n += int64(len(s.ids)) * perID
	for _, id := range s.ids {
		n += int64(len(id))
	}
	return n
}

// cacheValue 是两份快照的共同契约：都要能用 TTL 判过期（泛型 lookup 需要读起点）。
//
// 用约束而不是在 lookup 里对 any 做类型断言：那样会在运行期 panic，而这里漏实现
// 一个方法本该在编译期就红。
type cacheValue interface {
	getStoredAt() time.Time
}

// lruCache 是带 TTL + LRU 的通用缓存：分面/总数与代表 id 快照共用同一份实现，
// 只是容量参数与字节估算不同（§10.3 / §11.1）。
//
// 为什么做成泛型而不是复制两份：两者的淘汰逻辑、过期语义、统计口径必须**逐字相同**
// （同一把锁、同样的时钟回拨处理），复制一份就意味着两处会慢慢分叉；而它们的差异
// 其实只有"值是什么、怎么算大小"。
//
// 并发模型：一把互斥锁保护"map + 链表 + 计数器"，**回源查询绝不在锁内执行**
// （否则整个检索会被串成一列）。
type lruCache[V cacheValue] struct {
	mu      sync.Mutex
	entries map[searchCacheKey]*list.Element
	lru     *list.List // 头部最新、尾部最旧

	ttl        time.Duration
	staleMax   time.Duration
	maxEntries int
	maxBytes   int64
	sizeOf     func(V) int64
	bytes      int64

	hits      int64
	misses    int64
	evictions int64
}

// cacheEntry 是 LRU 链表里的节点值（key 冗余存放，淘汰时才能反查 map）。
type cacheEntry[V cacheValue] struct {
	key  searchCacheKey
	val  V
	size int64
	// refreshing 标记"这一份**条目**的后台刷新已经有归属"（§12.2 的去重）。
	//
	// 为什么记在条目上而不是外部 map：它描述的正是"这个代际的这份条目"，
	// 条目被重建（store 换新节点）/淘汰/删除时标记自动消失，不会留下随筛选组合增长的键表。
	// 也正因为"换了新节点就等于新一代际"，一次成功的刷新天然解锁下一次到期后的刷新。
	refreshing bool
}

// newLRU 构造一份空缓存（调用方传入**已归一**的容量参数）。
//
// staleMax 是陈旧上限（§12.1）：`ttl × StaleMaxFactor`。它与 ttl 一起传进来而不是让
// lruCache 自己去乘倍数：倍数属于配置语义（0/负值已经在 normalized() 里回落），
// 缓存只该看到"到什么时候必须重建"这个时间点。
func newLRU[V cacheValue](ttl, staleMax time.Duration, maxEntries int, maxBytes int64, sizeOf func(V) int64) *lruCache[V] {
	return &lruCache[V]{
		entries:    make(map[searchCacheKey]*list.Element, maxEntries),
		lru:        list.New(),
		ttl:        ttl,
		staleMax:   staleMax,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		sizeOf:     sizeOf,
	}
}

// searchCache / idCache 是同一实现的两种实例（别名让调用点读起来仍是两个具体缓存）。
type searchCache = lruCache[facetSnapshot]
type idCache = lruCache[idSnapshot]

// staleMaxOf 把"TTL × StaleMaxFactor"算成时间点（两份缓存共用同一条口径）。
//
// 单独成函数是为了让两份缓存**不可能**配上不同的陈旧上限：§12.1 的上限讲的是"这个键
// 最多陈旧多久"，而两份缓存服务的是同一个键——一边 5×、另一边 3× 只会让"用 stale 的
// ids 出页"与"分面已经同步重建"交错出现。
func staleMaxOf(cfg Config) time.Duration {
	return cfg.CacheTTL * time.Duration(cfg.StaleMaxFactor)
}

// newSearchCache 构造「分面 + 总数」缓存（调用点：App.New 里的 normalized() 之后）。
func newSearchCache(cfg Config) *searchCache {
	return newLRU(cfg.CacheTTL, staleMaxOf(cfg), cfg.CacheSize, cfg.CacheMaxBytes,
		func(s facetSnapshot) int64 { return snapshotBytes(s.facets) })
}

// newIDCache 构造「代表 id 快照」缓存（容量独立：§11.1 要求单列 8 份 / 32 MiB）。
func newIDCache(cfg Config) *idCache {
	return newLRU(cfg.CacheTTL, staleMaxOf(cfg), cfg.IdSnapshotSize, cfg.IdSnapshotMaxBytes,
		func(s idSnapshot) int64 { return s.sizeOf() })
}

// cacheLookupState 是缓存命中判定的三态（设计稿 §12.1）：
//
//	fresh : age ≤ TTL                —— 命中，直接用；
//	stale : TTL < age ≤ TTL×上限     —— 同键过期：**可以用旧数据出页**，但要顺手后台重建；
//	miss  : 无条目，或 age > 上限    —— 同步重建（SWR 之前的唯一路径）。
//
// 为什么必须是三态而不是"有效/无效"：SWR 的整个收益来自"stale 既不是命中也不是未命中"——
// 它要既能立刻返回，又要能被观测、并触发一次后台重建。把它并进任一侧都会丢掉一边
// （并进 fresh → 永远不刷新；并进 miss → 回到 TTL 尖峰）。
type cacheLookupState int

const (
	// cacheMiss 是"没有可用条目"：无条目，或已超过陈旧上限（条目当场删除）。
	cacheMiss cacheLookupState = iota
	// cacheFresh 是"TTL 之内"。
	cacheFresh
	// cacheStale 是"同键、过期但仍在陈旧上限之内"（§12.1）。
	cacheStale
)

// String 让断言/日志里的状态可读（%v 打出来是 fresh 而不是 1）。
func (s cacheLookupState) String() string {
	switch s {
	case cacheFresh:
		return "fresh"
	case cacheStale:
		return "stale"
	default:
		return "miss"
	}
}

// lookupState 取一份条目并给出三态判定；命中（fresh/stale）时把条目提到 LRU 头部。
//
// 与 SWR 之前的 lookup 相比，只有"过期之后怎么处理"变了：
//   - 陈旧上限之内**不删**条目（它还要继续服务到重建成功，或直到超过上限）；
//   - 超过上限才当场删除。留着它只会占容量，并让后续请求反复走过期判定——
//     而删掉之后那一次请求会同步重建，正好把数据带回真实值。
//
// 时钟回拨（now < storedAt）时 age 为负，按 fresh 处理：回拨只可能来自 NTP 校正，
// 把它当过期会让整批缓存瞬间失效，而偏旧的上界仍由下一次真正超时的判定兜住。
//
// hits 把 stale 也算进去（它确实服务了一次）；"这次响应到底新不新"由 App 层的
// staleServed 单独记账（§12.3）——两个数字回答的是不同的问题。
func (c *lruCache[V]) lookupState(key searchCacheKey, now time.Time) (V, cacheLookupState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		var zero V
		return zero, cacheMiss
	}
	entry := el.Value.(*cacheEntry[V])
	age := now.Sub(entry.val.getStoredAt())
	if age <= c.ttl {
		c.lru.MoveToFront(el)
		c.hits++
		return entry.val, cacheFresh
	}
	if age <= c.staleMax {
		// stale 也算一次使用：它正在**承担**这个键的响应（后台刷新还在跑），
		// 这时把它淘汰掉会让随后的请求直接掉进同步重建。
		c.lru.MoveToFront(el)
		c.hits++
		return entry.val, cacheStale
	}
	c.removeElement(el)
	c.misses++
	var zero V
	return zero, cacheMiss
}

// store 写入一份快照，并按条数/字节预算从尾部淘汰。
func (c *lruCache[V]) store(key searchCacheKey, val V) {
	size := c.sizeOf(val)
	c.mu.Lock()
	defer c.mu.Unlock()
	// 覆盖同一个键：先按旧尺寸扣减，避免字节预算慢慢漂高。
	if existing, ok := c.entries[key]; ok {
		c.removeElement(existing)
	}
	// 单条就超预算：不存。缓存只是加速手段，不是正确性依赖——为一份超大快照
	// 把整张表挤空（然后自己也被挤掉）是纯亏损。
	if c.maxEntries <= 0 || size > c.maxBytes {
		return
	}
	el := c.lru.PushFront(&cacheEntry[V]{key: key, val: val, size: size})
	c.entries[key] = el
	c.bytes += size
	for c.lru.Len() > c.maxEntries || c.bytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
		c.evictions++
	}
}

// remove 主动删掉一个键（快照失效时用：§11.2 第 4 步"删除该条目并按未命中回源"）。
func (c *lruCache[V]) remove(key searchCacheKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.removeElement(el)
	}
}

// claimStaleRefresh 尝试为"这份陈旧条目"登记一次后台刷新；返回 true 表示本次请求负责刷新。
//
// 为什么需要它（而不只是靠单飞）：单飞只保证"同一时刻只有一个重建在跑"，管不住
// **刷新结束之后**这条边界——刷新失败、或刷新成功但这一份没有被写回（例如快照超出预算），
// 条目仍然是同一个代际、仍然过期，于是每个后续请求都会再起一次重建。TTL=30 s 时
// 一次后台失败会变成"每个请求 443 ms 的重建循环"，比不做 SWR 还糟。
//
// 语义按 §12.2 的字面口径：**同一代际只刷新一次**；失败之后继续用旧快照服务，
// 直到超过陈旧上限由下一次请求同步重建（那时条目被换掉，标记自然清空）。
func (c *lruCache[V]) claimStaleRefresh(key searchCacheKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return false
	}
	entry := el.Value.(*cacheEntry[V])
	if entry.refreshing {
		return false
	}
	entry.refreshing = true
	return true
}

// removeElement 摘掉一个节点并更新索引与字节账（调用方必须持有 mu）。
func (c *lruCache[V]) removeElement(el *list.Element) {
	entry := el.Value.(*cacheEntry[V])
	c.lru.Remove(el)
	delete(c.entries, entry.key)
	c.bytes -= entry.size
}

// stats 返回累计命中/未命中/淘汰数与当前占用字节。
func (c *lruCache[V]) stats() (hits, misses, evictions, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.evictions, c.bytes
}

// storedAt 是两份快照共有的字段（放方法里：泛型 lookup 靠它判 TTL 是否到期）。
func (s facetSnapshot) getStoredAt() time.Time { return s.storedAt }

func (s idSnapshot) getStoredAt() time.Time { return s.storedAt }

// facetSlotBytes 是单个分面条目的固定开销估计（两个字符串头 + int + 指针开销）。
const facetSlotBytes = 48

// snapshotBytes 估算一份分面占用的字节数。
//
// 为什么估算而不精确计量：缓存预算是个**容量上限**（32 MiB），不是内存审计；
// 精确计量要遍历字符串头/切片头，代价比省下的几 MiB 更不值得。估算刻意**偏保守**
// （宁可多算）：多算只让淘汰提前发生，少算会让进程真的超预算。
func snapshotBytes(f domain.Facets) int64 {
	n := int64(128) // 快照自身（int + 时间 + 五个切片头）的粗估
	for _, counts := range [][]domain.FacetCount{f.Author, f.Work, f.Character, f.Rating, f.Custom} {
		n += int64(len(counts)) * facetSlotBytes
		for _, c := range counts {
			n += int64(len(c.TagID) + len(c.Name))
		}
	}
	return n
}

// searchCacheKeyFor 计算缓存键（设计稿 §10.2；§11.1 复用同一个键）：
//
//	sha256(policyEpoch | catalogEpoch | ungrouped | 可见性签名 | 归一关键词 | 排序后的分面筛选)
//
// 每一维的取舍：
//   - **两份代次进键**：目录/标签/组/发布/来源状态变化 bump catalogEpoch，策略与
//     成员关系 bump policyEpoch，于是"内容变了"自然表现为新键，不需要显式失效；
//   - **收敛模式进键**：grouped 与 ungrouped 返回的根本不是同一个集合（一行代表整组
//     vs 一行一个版本），总数与分面的口径也不同；
//   - **可见性签名 = 组 ID 排序拼接**：visibleClause 只看 GroupIDs（不看 Role/UserID，
//     见 sqlite/visibility.go 的注释），所以同一组集合的用户必然得到同一份可见集，
//     缓存可以共享。**不含 userID** 是有意的：否则"同组 N 个用户"会各占一份缓存，
//     命中率被用户数整除；
//   - **不含 cursor / limit**：分面与总数与分页位置无关，翻页共用同一份（§10.2）；
//     代表 id 快照同理——它存的是**整份**列表，分页由调用方按下标切（§11.3）。
//     把 cursor 写进键会让每一页各占一份快照，正好抵消快照的意义；
//   - **跳过标志不进键**：SkipFacets/SkipTotal 是**读路径产物**（由缓存层置真），
//     不是查询语义的一部分；把它们写进键会让"命中"永远算不到"未命中"的回填上。
//
// 归一关键词直接取解析产物（PrefixTerms / CJKLiterals）：它们已经是 NFKC + casefold
// 后的词元（internal/search 的解析器保证），再排一次序只为了"词序无关"——
// FTS 与字面分支都是 AND 语义，`miku hatsune` 与 `hatsune miku` 是同一个查询。
func searchCacheKeyFor(vis domain.VisibilityFilter, spec domain.SearchSpec) searchCacheKey {
	h := sha256.New()

	keyInt64(h, vis.PolicyEpoch)
	keyInt64(h, vis.CatalogEpoch)
	keyBool(h, spec.Ungrouped)

	// 可见性签名：排序后拼接（顺序无关），长度前缀避免 "ab"+"c" 与 "a"+"bc" 撞车。
	groups := make([]string, len(vis.GroupIDs))
	for i, g := range vis.GroupIDs {
		groups[i] = string(g)
	}
	sort.Strings(groups)
	keyStrings(h, groups)

	// 两组关键词分开写：它们走**不同的匹配分支**（FTS 前缀 vs 字面包含），
	// 把同一个词从一组挪到另一组会改变查询语义，因此不能混在一个列表里比较。
	keyStrings(h, sortedCopy(spec.PrefixTerms))
	keyStrings(h, sortedCopy(spec.CJKLiterals))

	// 分面筛选：类型之间是 AND（类型本身是键的一部分），类型之内是 OR（顺序无关）。
	for _, typ := range domain.FacetTypes {
		ids := spec.Filters.ForType(typ)
		tags := make([]string, len(ids))
		for i, id := range ids {
			tags[i] = string(id)
		}
		sort.Strings(tags)
		keyStrings(h, tags)
	}

	var out searchCacheKey
	copy(out[:], h.Sum(nil))
	return out
}

// sortedCopy 返回排序后的副本（不改调用方的切片：spec 可能被别人复用）。
func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// keyInt64 / keyBool / keyStrings 是键编码的原语：全部带长度/定宽前缀，
// 保证不同的维度组合不会被拼成同一串字节（键碰撞的代价是"串味"的缓存）。
func keyInt64(h hash.Hash, v int64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	h.Write(b[:])
}

func keyBool(h hash.Hash, v bool) {
	var b [8]byte
	if v {
		binary.BigEndian.PutUint64(b[:], 1)
	}
	h.Write(b[:])
}

func keyStrings(h hash.Hash, values []string) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(len(values)))
	h.Write(b[:])
	for _, v := range values {
		binary.BigEndian.PutUint64(b[:], uint64(len(v)))
		h.Write(b[:])
		h.Write([]byte(v))
	}
}

// ---------------------------------------------------------------------------
// 单飞
// ---------------------------------------------------------------------------

// errCacheLeaderAborted 是"领头者没跑完就退出了"（panic 传播路径）时发给等待者的错误。
//
// 为什么不能发零快照：等待者拿到 total=0 + 空分面会**当作真相**写进响应
// （"共 0 个结果"），而真实原因是回源没跑完。宁可让等待者自己整查一次。
var errCacheLeaderAborted = errors.New("app: search cache leader aborted")

// flightCall 是一次"同键正在回源"的登记项。
//
// 为什么自己实现而不用 golang.org/x/sync/singleflight：本仓库的依赖清单是刻意
// 收紧的（go.mod 只有 5 个直接依赖），为一个 60 行的 map+channel 引入新依赖不划算。
type flightCall struct {
	// done 在领头者发布结果（或失败）后关闭；等待者据此苏醒。
	done chan struct{}
	// snap / ids / err 只在 done 关闭后读取（close 建立 happens-before）。
	//
	// 一次回源同时产出两份缓存，因此单飞也必须是**一份**：分成两个 singleflight
	// 会让同键并发建出两套不一致的快照/分面（总数与 id 条数对不上）。
	snap facetSnapshot
	ids  *idSnapshot
	err  error
}

// searchFlight 是同键回源的登记表（两条缓存共用）。
//
// 它同时是 §12 三个可观测计数的家：这些计数描述的是"重建这个动作"与"用旧快照服务"
// （跨两份缓存、跨请求），而单飞登记本来就是唯一横跨这些概念的共享状态。
// 与 calls 共用一把锁：三者都是"每次重建/每次 stale 响应"级别的低频计数，多一把锁
// 只会多一条要维护的加锁顺序。
type searchFlight struct {
	mu    sync.Mutex
	calls map[searchCacheKey]*flightCall

	// §12.3 的可观测项。
	swr swrCounters
}

// swrTrigger 是"哪一份缓存条目触发了这次后台重建"（§12.3 的诊断维度）。
//
// 为什么需要这一维：一次到期到底该产生 1 次还是 2 次后台重建，是 SWR 唯一容易做错的
// 计数口径（分面缓存与 id 快照是两份独立 LRU，各自都能判过期）。把触发方拆开之后
// `facetRefreshes + snapshotRefreshes == refreshes` 就是可断言的不变式：
// 恒等式成立说明"一次到期只触发一次"，不成立就说明有重复触发。
type swrTrigger int

const (
	// triggerFacet 表示这次重建由**分面条目**过期触发（两份条目同时过期时的常态：
	// 分面缓存先被查）。合并刷新会同时重建两份，所以 id 快照不会因此再触发一次。
	triggerFacet swrTrigger = iota
	// triggerSnapshot 表示这次重建由**id 快照条目**过期触发（只在"分面新鲜、快照过期"
	// 的失配窗口出现，例如上一次刷新只写回了分面）。
	triggerSnapshot
)

// swrCounters 是 §12.3 的累计计数。
type swrCounters struct {
	staleServed int64
	refreshes   int64
	// 下面两个按**触发方**拆分，恒有 facetRefreshes + snapshotRefreshes == refreshes。
	facetRefreshes    int64
	snapshotRefreshes int64
	errors            int64
	// facetFallbacks 数「单遍分面退回 FacetsVisible」的次数（设计稿 §13.4 的退路）。
	//
	// 为什么要有计数（日志之外）：退路在**结果上完全不可见**——分面仍然正确，只是每次
	// 重建都白扫一遍可见集。没有这个数字，"单遍一直失败"只能表现为"写后第一个请求总是慢"，
	// 而那正是 §13 要修的症状本身（会被误读成"优化没生效"）。
	//
	// 为什么放在 flight 上而不是 App 上：这条路径只在缓存重建里跑（searchLead /
	// refreshInBackground），而 flight 就是"每次重建"的登记表；而且它是唯一横跨请求
	// goroutine 与后台刷新 goroutine 的共享状态。计数与 calls 共用一把锁：它同样是
	// "每次重建"级别的低频写。
	facetFallbacks int64
}

func newSearchFlight() *searchFlight {
	return &searchFlight{calls: make(map[searchCacheKey]*flightCall)}
}

// recordStaleServed 记一次"用陈旧快照出页"（§12.3）。
func (f *searchFlight) recordStaleServed() {
	f.mu.Lock()
	f.swr.staleServed++
	f.mu.Unlock()
}

// recordBackgroundRefresh 记一次"后台重建起来了"，并按触发方计入一侧。
//
// 记在 goroutine 里（而不是发起处）是有意的：它必须与 errors 互斥地解释——
// 只有"起来了但没成功"才算错误，若在发起处计数，"登记后立刻发现 ctx 已取消"这类
// 情况会让 refreshes 与 errors 都是 1，读数字的人分不清是"没起来"还是"起来了但失败"。
func (f *searchFlight) recordBackgroundRefresh(trigger swrTrigger) {
	f.mu.Lock()
	f.swr.refreshes++
	if trigger == triggerSnapshot {
		f.swr.snapshotRefreshes++
	} else {
		f.swr.facetRefreshes++
	}
	f.mu.Unlock()
}

// recordBackgroundError 记一次后台重建失败。
func (f *searchFlight) recordBackgroundError() {
	f.mu.Lock()
	f.swr.errors++
	f.mu.Unlock()
}

// recordFacetFallback 记一次「单遍分面失败 → 退回 FacetsVisible」（设计稿 §13.4 的退路）。
func (f *searchFlight) recordFacetFallback() {
	f.mu.Lock()
	f.swr.facetFallbacks++
	f.mu.Unlock()
}

// facetFallbackCount 返回退路的累计次数（用例断言；生产靠同一处的 Warn 日志告警）。
func (f *searchFlight) facetFallbackCount() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.swr.facetFallbacks
}

// swrStats 返回累计计数（调用方：App.SWRStats / App.CacheSWRStats）。
func (f *searchFlight) swrStats() swrCounters {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.swr
}

// begin 登记"同键回源中"。返回登记项与"自己是不是领头者"。
//
// 领头者负责真正回源并调用 finish；其余等待者在 done 上等结果。
// 注意：等待者**不参与回源**，因此并发 10 个同键请求只会产生 1 次完整查询、
// 1 次快照构建（§10.5、§11.5）。
func (f *searchFlight) begin(key searchCacheKey) (*flightCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if call, ok := f.calls[key]; ok {
		return call, false
	}
	call := &flightCall{done: make(chan struct{})}
	f.calls[key] = call
	return call, true
}

// finish 由领头者调用：发布结果（或错误）给所有等待者，并撤销登记。
func (f *searchFlight) finish(key searchCacheKey, call *flightCall, snap facetSnapshot, ids *idSnapshot, err error) {
	f.mu.Lock()
	call.snap, call.ids, call.err = snap, ids, err
	if f.calls[key] == call {
		delete(f.calls, key)
	}
	f.mu.Unlock()
	// 先写字段、后关闭：close 建立 happens-before，等待者看到的一定是写好的值。
	close(call.done)
}

// ---------------------------------------------------------------------------
// 与检索用例的接缝
// ---------------------------------------------------------------------------

// searchOutcome 是一次检索的产物：结果 + 本页首行在代表 id 快照里的下标。
//
// start < 0 表示"这次没有可用的快照"（缓存关闭、快照不可用、退路路径）：调用方据此
// 不写游标的 offset 提示——宁可少一个提示，也不写一个自己都不确定的下标。
type searchOutcome struct {
	res *domain.SearchResult
	// start 是本页**第一行**在快照里的下标（游标定位的结果）。
	start int
}

// noSnapshotStart 是"没有快照可用"的标记值。
const noSnapshotStart = -1

// searchWithCache 在两层缓存之上执行一次检索（设计稿 §10.5 + §11.2 + §12.2）。
//
// 路径（按判定顺序）：
//   - 关闭缓存（a.cache == nil）→ 直接整查；
//   - 分面可用 + 快照可用（fresh，或 SWR 开时的 stale）→ 用快照出页
//     （stale 的那一次还会**异步**触发一次后台重建，见 serveStaleAndRefresh）；
//   - 分面可用但快照不可用（预算淘汰 / 超过陈旧上限）→ 退回 §10 的命中路径（只查列表）；
//   - 未命中（无条目 / 超上限 / SWR 关闭时的过期）→ 单飞：领头者整查 + 构建两份缓存；
//   - 快照与行对不上（有 id 取不回）→ 删快照、按未命中**同步**回源（§11.2 第 4 步，
//     §12.2 明确要求陈旧快照也不打折——安全优先于"少付一次重建"）。
//
// 关键不变量：**Items 永不来自缓存**。即使请求拿的是别人的（或更旧的）快照，也必须在
// 自己的事务里按 id 回表（可见集、行内容都可能与产出快照的那一笔不同）。
//
// 事务边界：整段逻辑在调用方的同一个 Tx 内执行（与 Authorizer.Resolve 同一个快照，
// 见 Search 的注释）。代价是等待者会**持有一个连接**等领头者回源；换来的是
// "可见性判定与结果集同快照"这条更强的正确性保证。注意**后台**重建不受此约束：
// 它自己开一个事务（refreshInBackground），因为请求的事务在响应返回时就没了。
func (a *App) searchWithCache(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec) (searchOutcome, error) {
	if a.cache == nil {
		res, err := tx.Models().SearchVisible(ctx, vis, spec)
		return searchOutcome{res: res, start: noSnapshotStart}, err
	}
	key := searchCacheKeyFor(vis, spec)
	now := a.clock.Now()
	fac, facState := a.cache.lookupState(key, now)
	if a.cacheUsable(facState) {
		snap, snapState := a.snapshots.lookupState(key, now)
		if !a.cacheUsable(snapState) {
			// 快照不在但聚合还在：那是 §10 就能回答的问题（列表实时查，数字来自缓存）。
			// 这条路**不算** staleServed：行本身是当次事务里查出来的。
			return a.searchListOnly(ctx, tx, vis, spec, fac)
		}
		out, hit, err := a.pageFromSnapshot(ctx, tx, vis, spec, fac, snap)
		if err != nil {
			return searchOutcome{}, err
		}
		if hit {
			if facState == cacheStale || snapState == cacheStale {
				// §12.2：同键过期 → 这一页照样立刻返回（上面已经出好了），
				// 同时记一次 staleServed，并**至多一次**地发起后台重建。
				a.serveStaleAndRefresh(key, vis, spec, facState == cacheStale, snapState == cacheStale)
			}
			return out, nil
		}
		// 有 id 取不回：快照已经与可见集对不上了（§11.2 第 4 步 / §12.2）。
		// 删掉它并按未命中回源，回源那一笔会顺手重建两份缓存——保守但正确，且只付一次代价。
		a.snapshots.remove(key)
	}

	call, leader := a.flight.begin(key)
	if !leader {
		select {
		case <-call.done:
		case <-ctx.Done():
			// 请求取消：不再等别人的回源。登记项由领头者负责撤销，这里不碰它。
			return searchOutcome{}, ctx.Err()
		}
		if call.err != nil {
			// 领头者失败（例如它那一笔事务的死锁重试耗尽）：不把别人的失败转嫁给
			// 本请求，自己整查一次。缓存不参与正确性，所以退化成"无缓存"是对的。
			res, err := tx.Models().SearchVisible(ctx, vis, spec)
			return searchOutcome{res: res, start: noSnapshotStart}, err
		}
		if call.ids != nil {
			out, hit, err := a.pageFromSnapshot(ctx, tx, vis, spec, call.snap, *call.ids)
			if err != nil {
				return searchOutcome{}, err
			}
			if hit {
				return out, nil
			}
			// 别人的快照对我也失效了（例如刚撤权）：本请求不再重复整查（那会把单飞
			// 放大成 N 次），退回"列表实时查 + 数字用快照"，并把失效条目删掉让后续重建。
			a.snapshots.remove(key)
		}
		return a.searchListOnly(ctx, tx, vis, spec, call.snap)
	}
	return a.searchLead(ctx, tx, vis, spec, key, call)
}

// cacheUsable 报告三态里"这一份能不能用来出页"。
//
// fresh 一定可以；stale 只在 SWR 开着时可以——关掉 SWR 之后 stale 一律按 miss 处理，
// 于是"TTL 到期即同步重建"就是关掉 SWR 的全部效果（§12.1 的开关语义：只影响延迟与
// 数字的瞬时新旧，不影响结果集）。
func (a *App) cacheUsable(s cacheLookupState) bool {
	switch s {
	case cacheFresh:
		return true
	case cacheStale:
		return a.cfg.SWREnabled()
	default:
		return false
	}
}

// serveStaleAndRefresh 在"已经用陈旧快照出好页"之后调用：记账一次 staleServed，
// 并在**这一代际还没有人认领**时发起一次后台重建（§12.2）。
//
// 先记账、后认领/起 goroutine：记账必须在响应写回之前完成，否则调用方观测到的会是
// "响应回来了，但 staleServed 没动"。
//
// facStale / snapStale 是刚刚查到的三态（用于决定认领哪一份条目、以及触发方统计）：
// 两份条目通常同时过期，分面缓存先被查，所以常态是认领分面条目——
// 一次到期因此只产生 **1** 次后台重建（合并刷新会同时重建两份）。
func (a *App) serveStaleAndRefresh(key searchCacheKey, vis domain.VisibilityFilter, spec domain.SearchSpec,
	facStale, snapStale bool) {
	a.flight.recordStaleServed()
	trigger, claimed := a.claimStaleRefresh(key, facStale, snapStale)
	if !claimed {
		// 这一代际已经有人负责刷新（正在跑、刚失败、或刷新只写回了一半）：按 §12.2
		// 继续用旧快照服务，直到超过陈旧上限由下一次请求同步重建。
		return
	}
	a.refreshInBackground(key, vis, spec, trigger)
}

// claimStaleRefresh 在**过期的条目本身**登记"这一代际的后台刷新已有归属"。
//
// 两份条目是同一个代际（buildCaches/storeCaches 一起写），所以两侧都要认领：
// 只认领一侧的话，"刷新只写回了一半"（例如快照超出预算、分面写回成功）会让下一次请求
// 从**另一侧**再触发一次刷新——同一代际就出现了第二次。两侧一起认领之后，不变式变成
// "一个过期代际至多一次后台重建"（比"每份缓存各自一次"更强的口径）。
//
// 触发方按"分面优先"记账：两侧同时过期时先被查到的就是分面，合并刷新会把两份一起重建，
// 因此 `facetRefreshes + snapshotRefreshes == refreshes` 恒成立（§12.3 的断言口径）。
func (a *App) claimStaleRefresh(key searchCacheKey, facStale, snapStale bool) (swrTrigger, bool) {
	claimed := false
	if facStale && a.cache.claimStaleRefresh(key) {
		claimed = true
	}
	if snapStale && a.snapshots.claimStaleRefresh(key) {
		claimed = true
	}
	if !claimed {
		return triggerFacet, false
	}
	if facStale {
		return triggerFacet, true
	}
	return triggerSnapshot, true
}

// refreshInBackground 异步重建同键的两份缓存（设计稿 §12.2）。
//
// 三条硬性约束：
//
//  1. **必须用独立的 ctx**：请求的 ctx 在响应写完之后立刻被 cancel，用它会让后台刷新
//     必然半途而废（表现为 backgroundErrors 永远在涨、缓存永远不更新）。这里用
//     context.Background() + swrRefreshTimeout，不继承请求 ctx 的任何取消或截止时间。
//  2. **单飞、不排队**：与同步重建共用 a.flight 的同一个按键登记。已经不是领头者
//     （同步重建或另一次后台刷新在跑）就**直接返回**——本条请求已经用旧快照出完页了，
//     既不必等，也不会被塞进队列（§12.2）。
//     调用方（serveStaleAndRefresh）还先做了**按条目代际**的认领（claimStaleRefresh），
//     所以除了"同时只有一个在跑"，还保证了"同一代际至多刷新一次"。
//  3. **失败不上抛**：只记 backgroundErrors 与一条 Warn 日志；旧快照继续服务到陈旧上限，
//     超过上限由下一次请求同步重建（§12.1）。认领标记不因失败而清除，正是为了不把
//     "一次 DB 抖动"放大成"每个请求都重试一次重建"。
//
// goroutine 的生命周期（App 没有 Close 钩子，所以写在这里）：Add 在请求线程上、
// Done 在 goroutine 退出时，二者之间最多 swrRefreshTimeout。组合根关闭时（关掉 store
// 的连接池）它的查询会失败 → 计入 backgroundErrors 后退出，既不持有请求资源，
// 也不会漏出错误结果，更不会阻塞进程退出。测试用 App.swrRefreshing.Wait() 确定性地等。
func (a *App) refreshInBackground(key searchCacheKey, vis domain.VisibilityFilter, spec domain.SearchSpec,
	trigger swrTrigger) {
	if a.flight == nil || !a.cfg.SWREnabled() {
		return
	}
	call, leader := a.flight.begin(key)
	if !leader {
		return
	}
	a.swrRefreshing.Add(1)
	go func() {
		defer a.swrRefreshing.Done()
		var (
			fac       facetSnapshot
			snap      *idSnapshot
			published bool
			err       error
		)
		defer func() {
			// 后台刷新绝不能把进程带走：它是纯加速路径，一个 nil 解引用式的编程错误
			// 在这里等于"可选优化把服务打挂"。与 internal/jobs 的 safeCall 同一条裁决：
			// panic 转成错误（可观测、可告警），旧快照继续服务到陈旧上限。
			if r := recover(); r != nil {
				err = fmt.Errorf("search: background refresh panic: %v", r)
			}
			// 什么都没发布（例如端口违约给出 (nil,nil)）→ 按"领头者中止"处理：
			// 万一有等待者（恰好在陈旧上限之外排队的请求），它们会自己整查，
			// 而不是拿到零快照被当成"共 0 个结果"。
			if !published && err == nil {
				err = errCacheLeaderAborted
			}
			if err != nil {
				a.flight.recordBackgroundError()
				a.log.Warn("search: background refresh failed", "err", err)
			}
			// finish 撤销登记并唤醒等待者；即便此刻没有人等也必须调用，
			// 否则这个键会永久占着单飞登记，后续请求再也触发不了刷新。
			a.flight.finish(key, call, fac, snap, err)
		}()

		ctx, cancel := context.WithTimeout(context.Background(), swrRefreshTimeout)
		defer cancel()
		a.flight.recordBackgroundRefresh(trigger)

		err = a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
			now := a.clock.Now()
			built, ids, berr := a.buildCaches(ctx, tx, vis, spec, now)
			if berr != nil {
				return berr
			}
			if ids != nil {
				a.storeCaches(key, built, *ids)
				fac, snap, published = built, ids, true
				return nil
			}
			// 快照存不下（太大 / 聚合失败）：至少把分面与总数刷新掉，口径与同步退路
			// 完全一致（§10 的老路径）。否则这份键的数字会一直陈旧到上限。
			res, rerr := tx.Models().SearchVisible(ctx, vis, spec)
			if rerr != nil {
				return rerr
			}
			if res == nil {
				return nil // 端口违约：不发布任何东西，等下一次请求/上限
			}
			built = facetSnapshot{total: res.TotalEstimate, facets: res.Facets, storedAt: now}
			a.cache.store(key, built)
			fac, published = built, true
			return nil
		})
	}()
}

// searchLead 是单飞里的领头者：**先建快照，再用快照出页**，并把两份缓存交给等待者。
//
// 为什么不是"整查 + 额外建快照"（round18 的裁决）：那样做会把"收敛 + 排序 + 回表"付两遍——
// 50k 实测 miss 从 647 ms 涨到 838 ms，多出来的正是 `ListRepresentativeIDs` 那一条（192 ms）。
// 现在的顺序是：
//
//  1. ListRepresentativeIDs（一条聚合）→ 整份有序 id + 每行可见版本数；
//  2. FacetsVisible（一条查询）        → 分面（它本来就要算一次）；
//  3. pageFromSnapshot（ByIDs ≤51 行） → 本页的行，顺序与 versionCount 都来自快照。
//
// 总数 = len(ids)，**不再**发窗口计数/列表查询（SkipTotal/SkipFacets 那套在命中路径才用）。
//
// 用 defer 发布结果而不是在每条返回路径上各写一次：panic 传播时等待者必须被唤醒，
// 否则它们会永久阻塞在一个已经不可能关闭的 channel 上（请求被取消只是其中一种运气）。
func (a *App) searchLead(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	key searchCacheKey, call *flightCall) (out searchOutcome, err error) {
	var (
		fac       facetSnapshot
		snap      *idSnapshot
		published bool
	)
	defer func() {
		if published {
			a.flight.finish(key, call, fac, snap, nil)
			return
		}
		if err == nil {
			err = errCacheLeaderAborted
		}
		a.flight.finish(key, call, facetSnapshot{}, nil, err)
	}()

	now := a.clock.Now()
	// 1) 快照 + 2) 分面：与**后台刷新**共用同一个函数（§12.2 明确要求不写第二份逻辑）。
	//    构建失败或"太大不值得存"时 snap 为 nil，退路见函数末尾。
	fac, snap, berr := a.buildCaches(ctx, tx, vis, spec, now)
	if berr != nil {
		return searchOutcome{}, berr
	}
	if snap != nil {
		// 3) 用快照出页：定位下标（§11.3 的 offset 提示 + (updatedAt,id) 核对）→ 切首页窗口 → 回表。
		page, hit, herr := a.pageFromSnapshot(ctx, tx, vis, spec, fac, *snap)
		if herr != nil {
			return searchOutcome{}, herr
		}
		if hit {
			// 两份缓存**一起**发布，且都在快照**可用之后**：若先写分面再建快照，中间的窗口里
			// 并发请求会"分面命中、快照未就绪"→ 各自退回只查列表（实测 10 并发首请求因此
			// 变成 10 次列表查询），单飞就漏了。
			a.storeCaches(key, fac, *snap)
			published = true
			return page, nil
		}
		// 同一事务里聚合与回表对不上（数据源被改坏/端口违约）：不缓存这份快照，退回整查。
		// 正确性优先——宁可多付一次整查，也不把一份对不上的快照发出去。
		a.log.Debug("search: snapshot page mismatch on miss; falling back to full query")
	}

	// 退路：快照建不出来（超过预算/查询失败）或对不上时，整查一次（§10 的老路径）。
	res, err := tx.Models().SearchVisible(ctx, vis, spec)
	if err != nil {
		return searchOutcome{}, err
	}
	// 防御端口违约（(nil, nil)）：后面要解引用，而正确形状是"空结果"。
	if res == nil {
		res = &domain.SearchResult{}
	}
	fac = facetSnapshot{total: res.TotalEstimate, facets: res.Facets, storedAt: now}
	a.cache.store(key, fac)
	published = true
	return searchOutcome{res: res, start: noSnapshotStart}, nil
}

// buildCaches 构建两份缓存的内容（**不写入**）。
//
// 这是"构建快照 + 分面"的**唯一**实现：同步未命中路径（searchLead）与后台刷新
// （refreshInBackground）共用它（§12.2 明确要求后台刷新与同步重建不写第二份逻辑——
// 两份逻辑迟早分叉，而分叉出来的结果差异只在半夜的后台刷新里出现）。
//
// 返回约定：
//
//	fac   —— 分面/总数快照；只有 snap != nil 时才有意义（总数 = 快照条数）；
//	snap  —— 代表 id 快照；nil 表示"这一份不值得存"（太大 / 聚合查询失败，见 buildIDSnapshot）；
//	fatal —— 让**本次回源**必然失败的错误（分面构建失败）。快照构建失败**不算** fatal：
//	         缓存只是加速手段，没有快照仍能把这一页整查出来。
func (a *App) buildCaches(ctx context.Context, tx Tx, vis domain.VisibilityFilter,
	spec domain.SearchSpec, now time.Time) (facetSnapshot, *idSnapshot, error) {
	snap := a.buildIDSnapshot(ctx, tx, vis, spec, now)
	if snap == nil {
		return facetSnapshot{}, nil, nil
	}
	// 分面：无分面筛选时用**单遍**（§13.2）——代表 id 列表这一步本来就要做，再批量取
	// 这些代表的标签就能在 Go 里聚合，省掉 FacetsVisible 对可见集的第二次全扫
	// （50k 实测那一条 247.6 ms）。有筛选时退回分类型查询（§13.1，见 facetsFor）。
	facets, err := a.facetsFor(ctx, tx, vis, spec, snap.ids)
	if err != nil {
		return facetSnapshot{}, nil, err
	}
	return facetSnapshot{total: len(snap.ids), facets: facets, storedAt: now}, snap, nil
}

// facetsFor 计算一次重建所需的分面（设计稿 §13）。
//
// 路径选择（§13.1 有意收窄）：
//
// facetsFor 计算一次重建所需的分面（设计稿 §13）。
//
// 路径选择（§13.1 有意收窄）：
//
//   - **没有分面筛选**（spec.Filters 为空）→ 单遍：代表 id 已经在手（ListRepresentativeIDs
//     的结果），把它们按 FacetCountBatch 分批交给 FacetCountsForModels **在数据库里**
//     聚合，Go 侧只做跨批合并 + 排序 + 截断（MergeFacetCounts）。
//     关键词不影响这个判断——它只是同一个 WHERE 条件，代表 id 列表里已经体现了。
//   - **有分面筛选** → 保持 FacetsVisible：每个类型要看"忽略自己"的集合，无法共享一次
//     扫描；这时硬套单遍只能给出一份错的（或需要多次扫描的）分面。
//
// 退路（§13.4）：单遍的某一批失败时退回 FacetsVisible。正确性不依赖加速手段，
// 因此这里**不**把错误上抛；但也不静默——记一次退路计数并打一条 Warn（按"重建"频率，
// 不是按请求频率，不会刷屏）。若不计数，"单遍一直失败"只能表现为"写后首个请求一直慢"，
// 而那正是本节要修的症状本身。**已算完的批次直接丢弃**：半份计数不能当分面用。
//
// ids 来自快照（**整份**代表列表，不是本页窗口）：分面是整份可见集的聚合，与分页无关。
func (a *App) facetsFor(ctx context.Context, tx Tx, vis domain.VisibilityFilter,
	spec domain.SearchSpec, ids []domain.ModelID) (domain.Facets, error) {
	if spec.Filters.IsEmpty() {
		batches := make([][]domain.FacetCount, 0, (len(ids)+FacetCountBatch-1)/FacetCountBatch)
		var err error
		for start := 0; start < len(ids); start += FacetCountBatch {
			end := start + FacetCountBatch
			if end > len(ids) {
				end = len(ids)
			}
			var part []domain.FacetCount
			part, err = tx.Models().FacetCountsForModels(ctx, ids[start:end])
			if err != nil {
				break
			}
			batches = append(batches, part)
		}
		if err == nil {
			return MergeFacetCounts(batches), nil
		}
		// 只有缓存重建会走到这里（searchLead / refreshInBackground），而那时 flight 必然
		// 存在（缓存关闭时整条缓存路径不存在，见 New）；判空是为了让直接调 buildCaches 的
		// 用例也不必先装配 flight。
		if a.flight != nil {
			a.flight.recordFacetFallback()
		}
		a.log.Warn("search: one-pass facet rebuild failed; falling back to facet query",
			"err", err, "ids", len(ids), "batches", len(batches))
	}
	return tx.Models().FacetsVisible(ctx, vis, spec)
}

// FacetCountBatch 是单遍重建时每批交给 FacetCountsForModels 的代表 id 数。
//
// 为什么是 1000：
//   - 绑定参数上限：SQLite 的 SQLITE_MAX_VARIABLE_NUMBER 是 32766，逐版本 50k 库若一条
//     IN 到底会直接 "too many SQL variables"（整次重建退路，比不做还慢）；
//   - 往返 vs 临时表：每批的 IN 列表会被物化成临时表再做 1000 次主键范围探测。批太大
//     （一条 5 万）临时表与语句解析变重，批太小（100）往返与临时表开销占比过高；
//     20k/10k 组基准库实测（Fix round 1 报告）：批 1000 与批 10000 的分面段总耗时差
//     在 1–2 ms 内，而批 1000 的单批临时表只有 1000 行、峰值内存更平滑。
//
// 导出是为了让适配器对照用例与基准按**同一个**口径切批：批大小一旦写进两处，
// "用例绿但线上换了批大小"就会变成没人测过的组合。
const FacetCountBatch = 1000

// MergeFacetCounts 把**若干批**标签计数合并成五类分面（设计稿 §13.2 第 3 步的 Go 侧）。
//
// 三件事，顺序不能变：
//  1. **跨批相加**：同一个 tag_id 在不同批里各有一段计数（数据库按批 GROUP BY），
//     必须相加。写成"后一批覆盖前一批"会把计数压成最后一批的数——批量大时表现为
//     "徽标数字少了一大截"，而单批数据集（小库、用例假件）完全看不出来；
//  2. 按 count DESC、name ASC 排序（name 并列时按 TagID 补足确定性；SQL 侧对并列
//     顺序未定义，这一条只影响卡在截断边界上的并列组）；
//  3. 每类型截断到 domain.FacetLimit 条——**只能在合并之后做**，否则跨批计数会变少。
//
// 空类型返回**空切片**而不是 nil：与两个适配器的分面输出一致（JSON 里是 [] 不是 null，
// reflect.DeepEqual 下也能与 SQL 路径逐字段对比）。未知类型直接丢弃（SQL 侧只数
// domain.FacetTypes 这五类）。
//
// 内存：入口只持有"每批几百条"的计数切片，合并后的 map 以**标签种类数**为上界
// （不是关联行数）——这正是 Fix round 1 要消掉的那 28 MB。
//
// 为什么导出：适配器层的等价用例要拿它和**真实 SQL** 的分面逐字段对照。在用例里复刻
// 一份合并/排序/截断逻辑等于让"实现"和"校验"一起漂。
func MergeFacetCounts(batches [][]domain.FacetCount) domain.Facets {
	type tagAcc struct {
		name  string
		typ   domain.TagType
		count int
	}
	acc := make(map[domain.TagID]*tagAcc, 256)
	for _, batch := range batches {
		for _, c := range batch {
			a, ok := acc[c.TagID]
			if !ok {
				acc[c.TagID] = &tagAcc{name: c.Name, typ: c.Type, count: c.Count}
				continue
			}
			// 同一标签在另一批里出现：**累加**（不是覆盖）。见函数注释第 1 条。
			a.count += c.Count
		}
	}
	out := domain.Facets{
		Author:    []domain.FacetCount{},
		Work:      []domain.FacetCount{},
		Character: []domain.FacetCount{},
		Rating:    []domain.FacetCount{},
		Custom:    []domain.FacetCount{},
	}
	for id, a := range acc {
		c := domain.FacetCount{TagID: id, Type: a.typ, Name: a.name, Count: a.count}
		switch a.typ {
		case domain.TagAuthor:
			out.Author = append(out.Author, c)
		case domain.TagWork:
			out.Work = append(out.Work, c)
		case domain.TagCharacter:
			out.Character = append(out.Character, c)
		case domain.TagRating:
			out.Rating = append(out.Rating, c)
		case domain.TagCustom:
			out.Custom = append(out.Custom, c)
		}
	}
	// 逐类型排序 + 截断。用指针遍历五个字段（而不是把切片装进一个临时 [][] 再写回）：
	// 截断会改切片头，写回必须落到结构体字段上，否则截断静默失效。
	for _, list := range []*[]domain.FacetCount{&out.Author, &out.Work, &out.Character, &out.Rating, &out.Custom} {
		sort.Slice(*list, func(i, j int) bool {
			a, b := (*list)[i], (*list)[j]
			if a.Count != b.Count {
				return a.Count > b.Count
			}
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			return a.TagID < b.TagID
		})
		if len(*list) > domain.FacetLimit {
			*list = (*list)[:domain.FacetLimit]
		}
	}
	return out
}

// storeCaches 把一次构建的结果**一起**写入两份缓存。
//
// 顺序（快照先、分面后）与"必须一起"的理由见 searchLead 里的注释：中间的窗口里
// 并发请求会看到"分面命中、快照未就绪"，各自退回只查列表，把单飞的效果抹掉。
func (a *App) storeCaches(key searchCacheKey, fac facetSnapshot, snap idSnapshot) {
	a.snapshots.store(key, snap)
	a.cache.store(key, fac)
}

// buildIDSnapshot 构建代表 id 快照；返回 nil 表示"这一份不存"（不是错误）。
//
// 不存的两种情况：
//   - 查询失败：本请求可以退回整查（见 searchLead 的退路），快照是纯加速，失败不该冒泡；
//   - 被 limit 截断：半个列表会让 TotalEstimate（= len(ids)）变成截断值，比不缓存更糟。
//
// 空结果**要存**：`kw_no_hit` 这类查询在 50k 上是"每次都整表扫一遍分面/计数"的重活，
// 存一份空快照后，后续命中只需要一次内存查表 + 空页（total=0）。
func (a *App) buildIDSnapshot(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	now time.Time) *idSnapshot {
	limit := snapshotQueryLimit(a.cfg.IdSnapshotMaxBytes)
	ids, counts, micros, err := tx.Models().ListRepresentativeIDs(ctx, vis, spec, limit)
	if err != nil {
		a.log.Debug("search: id snapshot build failed", "err", err)
		return nil
	}
	if limit > 0 && len(ids) >= limit {
		a.log.Debug("search: id snapshot refused (larger than budget)",
			"ids", len(ids), "limit", limit, "maxBytes", a.cfg.IdSnapshotMaxBytes)
		return nil
	}
	// 三个切片必须一一对齐：错位会让 versionCount/游标定位取到别人的行。
	// 这是端口违约的自检，不是业务分支（适配器永远等长返回）。
	if len(counts) != len(ids) || len(micros) != len(ids) {
		a.log.Debug("search: id snapshot refused (ragged slices)",
			"ids", len(ids), "counts", len(counts), "micros", len(micros))
		return nil
	}
	return &idSnapshot{ids: ids, counts: counts, micros: micros, storedAt: now}
}

// snapshotQueryLimit 把字节预算换算成"最多能存多少条 id"，作为快照查询的硬上限。
//
// 除的是每条 id 的**固定开销**（不含 id 字节数），所以换出来的是上限而不是精确值：
// 截断判定只看"返回条数 >= limit"，偏大偏小都只影响"这份快照存不存"，不影响正确性。
func snapshotQueryLimit(maxBytes int64) int {
	if maxBytes <= 0 {
		return 0
	}
	const perIDFloor = 28 // 字符串头 + int32 + int64，不含 id 字节
	return int(maxBytes/perIDFloor) + 1
}

// pageFromSnapshot 是快照命中路径：按游标定位 → 切 51 个 id → 回表 → 按快照顺序重排。
//
// 返回 hit=false 表示"有 id 取不回"：调用方必须把它当快照失效处理（§11.2 第 4 步），
// **不能**用剩下的行拼一个缺页返回——那正是"代次漏 bump + 代表版本刚被挡掉"时
// 会多给或少给一条模型的路径。
func (a *App) pageFromSnapshot(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	fac facetSnapshot, snap idSnapshot) (searchOutcome, bool, error) {
	start := snap.locate(spec.After)
	if start > len(snap.ids) {
		start = len(snap.ids)
	}
	limit := spec.Limit
	if limit <= 0 {
		limit = 1
	}
	end := start + limit + 1
	if end > len(snap.ids) {
		end = len(snap.ids)
	}
	window := snap.ids[start:end]
	if len(window) == 0 {
		// 游标越过末页：空页 + 快照里的总数（与回源路径同一个答案）。
		return searchOutcome{
			res: &domain.SearchResult{
				Facets:        fac.facets,
				TotalEstimate: len(snap.ids),
				PolicyEpoch:   vis.PolicyEpoch,
			},
			start: noSnapshotStart,
		}, true, nil
	}

	// 纵深防御：回表仍带完整可见性谓词（§11.1），所以快照再旧也取不回被挡掉的行。
	rows, err := tx.Models().ByIDs(ctx, vis, window)
	if err != nil {
		return searchOutcome{}, false, err
	}
	if len(rows) != len(window) {
		return searchOutcome{}, false, nil
	}
	byID := make(map[domain.ModelID]domain.ModelSummary, len(rows))
	for _, s := range rows {
		byID[s.ID] = s
	}
	// 按**快照顺序**重排：ByIDs 不保证顺序（SQL 侧排序只会白付一次 filesort），
	// 而列表顺序是语义（updated_at DESC, id ASC）。
	items := make([]domain.ModelSummary, 0, len(window))
	for k, id := range window {
		summary, ok := byID[id]
		if !ok {
			// 条数相等但内容对不上（端口违约）：同样按失效处理，不在缺行的页面上碰运气。
			return searchOutcome{}, false, nil
		}
		// versionCount 取快照里的 counts（§11.2 第 4 步）：那是一次聚合算出来的可见版本数，
		// 回表侧算不出来（它需要另一条 GROUP BY，正是快照要省掉的东西）。
		summary.VersionCount = int(snap.counts[start+k])
		items = append(items, summary)
	}
	return searchOutcome{
		res: &domain.SearchResult{
			Items:         items,
			Facets:        fac.facets,
			TotalEstimate: len(snap.ids),
			PolicyEpoch:   vis.PolicyEpoch,
		},
		start: start,
	}, true, nil
}

// searchListOnly 是 §10 的命中路径（快照不可用时的退路）：只取列表，分面与总数来自缓存。
func (a *App) searchListOnly(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	snap facetSnapshot) (searchOutcome, error) {
	// spec 是值拷贝：给适配器的这份副本带上"跳过聚合"的标志，不影响调用方。
	spec.SkipFacets = true
	spec.SkipTotal = true
	res, err := tx.Models().SearchVisible(ctx, vis, spec)
	if err != nil {
		return searchOutcome{}, err
	}
	if res == nil {
		res = &domain.SearchResult{}
	}
	// 分面切片**按值共享**：适配器每次查询都新建切片，缓存侧只读，
	// 因此不需要深拷贝（任何一方要改都必须先复制）。
	res.Facets = snap.facets
	res.TotalEstimate = snap.total
	return searchOutcome{res: res, start: noSnapshotStart}, nil
}
