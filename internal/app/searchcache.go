package app

// 本文件是「分面 + 总数」缓存（设计稿 §10，用户批准方案 A）。
//
// 动机（§10）：50k 模型下一次浏览要**扫三遍可见集**——分面 375 ms + 列表 275 ms +
// 总数 149 ms。列表那一遍省不掉（随游标变化、必须实时反映 ACL），所以只缓存
// 分面与总数这两类"同一个键下答案相同"的聚合。
//
// 安全不变量（§10.1，最重要的一条）：**绝不缓存 Items**。
// 缓存里只有 TotalEstimate + Facets + 生成时间，因此失效最多让"共 N 个"与徽标
// 数字短暂偏旧，**不可能多给或少给一条模型**，也不会越过 ACL：命中路径的条目
// 永远来自当次事务内的实时查询（见 App.searchListOnly）。

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"sort"
	"sync"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 分面/总数缓存的默认参数（设计稿 §10.3）。
const (
	// defaultCacheTTL 是兜底有效期：代次漏 bump 的路径最多偏旧 30 s。
	defaultCacheTTL = 30 * time.Second
	// defaultCacheEntries 是 LRU 条数上限（512 条键，够覆盖"几十个筛选组合 × 若干组集合"）。
	defaultCacheEntries = 512
	// defaultCacheMaxBytes 是 LRU 字节预算（32 MiB）。分面每类最多 200 条，
	// 单份快照通常几 KB；32 MiB 能装下几百份仍留足余量，又不会让缓存变成内存黑洞。
	defaultCacheMaxBytes int64 = 32 << 20
)

// searchCacheKey 是缓存键：sha256 摘要定长、可直接做 map 键，也不泄露组/用户 ID。
type searchCacheKey [sha256.Size]byte

// facetSnapshot 是缓存内容：**只有**总数与分面（+ 生成时间），没有 Items（§10.1）。
//
// 字段未导出 + 只在包内使用：缓存不对外暴露，任何"顺手把 Items 塞进来"的改动
// 都得先改这个类型，评审能看见。
type facetSnapshot struct {
	total    int
	facets   domain.Facets
	storedAt time.Time
}

// cacheEntry 是 LRU 链表里的节点值（key 冗余存放，淘汰时才能反查 map）。
type cacheEntry struct {
	key  searchCacheKey
	snap facetSnapshot
	size int64
}

// inflightSearch 是一次"同键正在回源"的登记项（单飞）。
//
// 为什么自己实现而不用 golang.org/x/sync/singleflight：本仓库的依赖清单是刻意
// 收紧的（go.mod 只有 5 个直接依赖），为一个 40 行的 map+channel 引入新依赖不划算。
type inflightSearch struct {
	// done 在领头者发布结果（或失败）后关闭；等待者据此苏醒。
	done chan struct{}
	// snap / err 只在 done 关闭后读取（close 建立 happens-before）。
	snap facetSnapshot
	err  error
}

// searchCache 是带 TTL + LRU + 单飞的分面/总数缓存。
//
// 并发模型：一把互斥锁保护"map + 链表 + 计数器"，**回源查询绝不在锁内执行**
// （否则整个检索会被串成一列）。单飞通过 inflight map 表达：同键只有一个领头者
// 回源，其余在 channel 上等它。
type searchCache struct {
	mu       sync.Mutex
	entries  map[searchCacheKey]*list.Element
	lru      *list.List // 头部最新、尾部最旧
	inflight map[searchCacheKey]*inflightSearch

	ttl        time.Duration
	maxEntries int
	maxBytes   int64
	bytes      int64

	hits      int64
	misses    int64
	evictions int64
}

// newSearchCache 用**已归一**的配置构造缓存（调用点：App.New 里的 normalized()）。
func newSearchCache(cfg Config) *searchCache {
	return &searchCache{
		entries:    make(map[searchCacheKey]*list.Element, cfg.CacheSize),
		lru:        list.New(),
		inflight:   make(map[searchCacheKey]*inflightSearch),
		ttl:        cfg.CacheTTL,
		maxEntries: cfg.CacheSize,
		maxBytes:   cfg.CacheMaxBytes,
	}
}

// lookup 取一份未过期的快照；命中时把条目提到 LRU 头部。
//
// 过期条目当场删除（而不是留着等淘汰）：TTL 是"漏 bump 的兜底"，留着一份已过期的
// 快照只占容量、还会让后续同样的键反复走过期判定。
func (c *searchCache) lookup(key searchCacheKey, now time.Time) (facetSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		return facetSnapshot{}, false
	}
	snap := el.Value.(*cacheEntry).snap
	// 时钟回拨（now < storedAt）时 now.Sub(...) 为负，按"仍有效"处理：
	// 因为回拨只可能来自 NTP 校正，把它当过期会让整批缓存瞬间失效，
	// 而偏旧的上界仍由下一次真正超时的 lookup 兜住。
	if now.Sub(snap.storedAt) >= c.ttl {
		c.removeElement(el)
		c.misses++
		return facetSnapshot{}, false
	}
	c.lru.MoveToFront(el)
	c.hits++
	return snap, true
}

// store 写入一份快照，并按条数/字节预算从尾部淘汰。
func (c *searchCache) store(key searchCacheKey, snap facetSnapshot) {
	size := snapshotBytes(snap.facets)
	c.mu.Lock()
	defer c.mu.Unlock()
	// 覆盖同一个键：先按旧尺寸扣减，避免字节预算慢慢漂高。
	if existing, ok := c.entries[key]; ok {
		c.removeElement(existing)
	}
	// 单条就超预算：不存。缓存只是加速手段，不是正确性依赖——为一份超大分面
	// 把整张表挤空（然后自己也被挤掉）是纯亏损。
	if c.maxEntries <= 0 || size > c.maxBytes {
		return
	}
	el := c.lru.PushFront(&cacheEntry{key: key, snap: snap, size: size})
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

// removeElement 摘掉一个节点并更新索引与字节账（调用方必须持有 mu）。
func (c *searchCache) removeElement(el *list.Element) {
	entry := el.Value.(*cacheEntry)
	c.lru.Remove(el)
	delete(c.entries, entry.key)
	c.bytes -= entry.size
}

// begin 登记"同键回源中"。返回登记项与"自己是不是领头者"。
//
// 领头者负责真正回源并调用 finish；其余等待者在 done 上等结果。
// 注意：等待者**不参与回源**，因此并发 10 个同键请求只会产生 1 次完整查询（§10.5）。
func (c *searchCache) begin(key searchCacheKey) (*inflightSearch, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if call, ok := c.inflight[key]; ok {
		return call, false
	}
	call := &inflightSearch{done: make(chan struct{})}
	c.inflight[key] = call
	return call, true
}

// finish 由领头者调用：发布结果（或错误）给所有等待者，并撤销登记。
func (c *searchCache) finish(key searchCacheKey, call *inflightSearch, snap facetSnapshot, err error) {
	c.mu.Lock()
	call.snap, call.err = snap, err
	if c.inflight[key] == call {
		delete(c.inflight, key)
	}
	c.mu.Unlock()
	// 先写字段、后关闭：close 建立 happens-before，等待者看到的一定是写好的值。
	close(call.done)
}

// stats 返回累计命中/未命中/淘汰数与当前占用字节。
func (c *searchCache) stats() (hits, misses, evictions, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses, c.evictions, c.bytes
}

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

// searchCacheKeyFor 计算缓存键（设计稿 §10.2）：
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
// 与检索用例的接缝
// ---------------------------------------------------------------------------

// errCacheLeaderAborted 是"领头者没跑完就退出了"（panic 传播路径）时发给等待者的错误。
//
// 为什么不能发零快照：等待者拿到 total=0 + 空分面会**当作真相**写进响应
// （"共 0 个结果"），而真实原因是回源没跑完。宁可让等待者自己整查一次。
var errCacheLeaderAborted = errors.New("app: search cache leader aborted")

// searchWithCache 在「分面/总数缓存」之上执行一次检索（设计稿 §10.5）。
//
// 三条路径：
//   - 关闭缓存（a.cache == nil）→ 直接整查；
//   - 命中 → 只取列表（SkipFacets/SkipTotal 置真），分面与总数用快照回填；
//   - 未命中 → 单飞：领头者整查并回填快照，等待者拿快照后**各自**再取一次列表。
//
// 关键不变量：**Items 永不来自缓存**。等待者即使拿到了别人的快照，也必须在
// 自己的事务里重新取列表——可见集、游标位置、排序都可能与领头者那一笔不同
// （尤其带 cursor 的翻页与刚撤销的 ACL）。这就是"命中路径只省聚合、不省列表"。
//
// 事务边界：整段逻辑在调用方的同一个 Tx 内执行（与 Authorizer.Resolve 同一个快照，
// 见 Search 的注释）。代价是等待者会**持有一个连接**等领头者回源；换来的是
// "可见性判定与结果集同快照"这条更强的正确性保证。先取样、再开事务会让撤销后的
// 策略有几十毫秒窗口被旧可见集放行，那不是可以拿吞吐换的东西。
func (a *App) searchWithCache(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	if a.cache == nil {
		return tx.Models().SearchVisible(ctx, vis, spec)
	}
	key := searchCacheKeyFor(vis, spec)
	if snap, ok := a.cache.lookup(key, a.clock.Now()); ok {
		return a.searchListOnly(ctx, tx, vis, spec, snap)
	}

	call, leader := a.cache.begin(key)
	if !leader {
		select {
		case <-call.done:
		case <-ctx.Done():
			// 请求取消：不再等别人的回源。登记项由领头者负责撤销，这里不碰它。
			return nil, ctx.Err()
		}
		if call.err != nil {
			// 领头者失败（例如它那一笔事务的死锁重试耗尽）：不把别人的失败转嫁给
			// 本请求，自己整查一次。缓存不参与正确性，所以退化成"无缓存"是对的。
			return tx.Models().SearchVisible(ctx, vis, spec)
		}
		return a.searchListOnly(ctx, tx, vis, spec, call.snap)
	}
	return a.searchLead(ctx, tx, vis, spec, key, call)
}

// searchLead 是单飞里的领头者：整查一次、回填缓存、把快照交给等待者。
//
// 用 defer 发布结果而不是在每条返回路径上各写一次：panic 传播时等待者必须被唤醒，
// 否则它们会永久阻塞在一个已经不可能关闭的 channel 上（请求被取消只是其中一种运气）。
func (a *App) searchLead(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	key searchCacheKey, call *inflightSearch) (res *domain.SearchResult, err error) {
	var (
		snap      facetSnapshot
		published bool
	)
	defer func() {
		if published {
			a.cache.finish(key, call, snap, nil)
			return
		}
		if err == nil {
			err = errCacheLeaderAborted
		}
		a.cache.finish(key, call, facetSnapshot{}, err)
	}()

	res, err = tx.Models().SearchVisible(ctx, vis, spec)
	if err != nil {
		return nil, err
	}
	// 防御端口违约（(nil, nil)）：后面要解引用，而正确形状是"空结果"。
	if res == nil {
		res = &domain.SearchResult{}
	}
	snap = facetSnapshot{total: res.TotalEstimate, facets: res.Facets, storedAt: a.clock.Now()}
	a.cache.store(key, snap)
	published = true
	return res, nil
}

// searchListOnly 是命中路径：只取列表，分面与总数来自快照。
func (a *App) searchListOnly(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec,
	snap facetSnapshot) (*domain.SearchResult, error) {
	// spec 是值拷贝：给适配器的这份副本带上"跳过聚合"的标志，不影响调用方。
	spec.SkipFacets = true
	spec.SkipTotal = true
	res, err := tx.Models().SearchVisible(ctx, vis, spec)
	if err != nil {
		return nil, err
	}
	if res == nil {
		res = &domain.SearchResult{}
	}
	// 分面切片**按值共享**：适配器每次查询都新建切片，缓存侧只读，
	// 因此不需要深拷贝（任何一方要改都必须先复制）。
	res.Facets = snap.facets
	res.TotalEstimate = snap.total
	return res, nil
}
