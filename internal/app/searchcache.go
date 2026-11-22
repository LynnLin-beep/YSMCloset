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
	// defaultIDSnapshotMaxBytes 是代表 id 快照的字节预算（16 MiB，§11.1）。
	//
	// 实测口径（见 round17-b 报告 §4）：一份 25k 组的快照 ≈ 1318 KiB（26 字符的 id），
	// 8 份 ≈ 10.3 MiB。预算取 16 MiB 是为了让**条数上限 8 与字节上限同时可达**：
	// 4 MiB 只装得下 3 份，等于把 §11.1 写的"8 份"悄悄降级，热门筛选组合一轮转就互相淘汰、
	// 退回 §10 的命中路径（不算错，只是白做了 §11）。
	// 装不下的库/组合数照样按 LRU 淘汰，淘汰后退回 §10，不会给出错误结果。
	// 更大规模（>30k 组）或更多热门组合请调 YMM_ID_SNAPSHOT_MAX_BYTES。
	defaultIDSnapshotMaxBytes int64 = 16 << 20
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
}

// newLRU 构造一份空缓存（调用方传入**已归一**的容量参数）。
func newLRU[V cacheValue](ttl time.Duration, maxEntries int, maxBytes int64, sizeOf func(V) int64) *lruCache[V] {
	return &lruCache[V]{
		entries:    make(map[searchCacheKey]*list.Element, maxEntries),
		lru:        list.New(),
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		sizeOf:     sizeOf,
	}
}

// searchCache / idCache 是同一实现的两种实例（别名让调用点读起来仍是两个具体缓存）。
type searchCache = lruCache[facetSnapshot]
type idCache = lruCache[idSnapshot]

// newSearchCache 构造「分面 + 总数」缓存（调用点：App.New 里的 normalized() 之后）。
func newSearchCache(cfg Config) *searchCache {
	return newLRU(cfg.CacheTTL, cfg.CacheSize, cfg.CacheMaxBytes,
		func(s facetSnapshot) int64 { return snapshotBytes(s.facets) })
}

// newIDCache 构造「代表 id 快照」缓存（容量独立：§11.1 要求单列 8 份 / 16 MiB）。
func newIDCache(cfg Config) *idCache {
	return newLRU(cfg.CacheTTL, cfg.IdSnapshotSize, cfg.IdSnapshotMaxBytes,
		func(s idSnapshot) int64 { return s.sizeOf() })
}

// lookup 取一份未过期的快照；命中时把条目提到 LRU 头部。
//
// 过期条目当场删除（而不是留着等淘汰）：TTL 是"漏 bump 的兜底"，留着一份已过期的
// 快照只占容量、还会让后续同样的键反复走过期判定。
func (c *lruCache[V]) lookup(key searchCacheKey, now time.Time) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		var zero V
		return zero, false
	}
	entry := el.Value.(*cacheEntry[V])
	// 时钟回拨（now < storedAt）时 now.Sub(...) 为负，按"仍有效"处理：
	// 因为回拨只可能来自 NTP 校正，把它当过期会让整批缓存瞬间失效，
	// 而偏旧的上界仍由下一次真正超时的 lookup 兜住。
	if now.Sub(entry.val.getStoredAt()) >= c.ttl {
		c.removeElement(el)
		c.misses++
		var zero V
		return zero, false
	}
	c.lru.MoveToFront(el)
	c.hits++
	return entry.val, true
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
type searchFlight struct {
	mu    sync.Mutex
	calls map[searchCacheKey]*flightCall
}

func newSearchFlight() *searchFlight {
	return &searchFlight{calls: make(map[searchCacheKey]*flightCall)}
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

// searchWithCache 在两层缓存之上执行一次检索（设计稿 §10.5 + §11.2）。
//
// 五条路径：
//   - 关闭缓存（a.cache == nil）→ 直接整查；
//   - 分面命中 + 快照命中 → **只回表**（ByIDs），分面/总数/顺序都来自缓存；
//   - 分面命中但快照不在（预算淘汰/被删）→ 退回 §10 的命中路径（只查列表）；
//   - 未命中 → 单飞：领头者整查 + 构建两份缓存，等待者拿快照各自回表；
//   - 快照与行对不上（有 id 取不回）→ 删快照、按未命中回源（§11.2 第 4 步）。
//
// 关键不变量：**Items 永不来自缓存**。即使等待者拿到了别人的快照，也必须在自己的
// 事务里按 id 回表（可见集、行内容都可能与领头者那一笔不同）。
//
// 事务边界：整段逻辑在调用方的同一个 Tx 内执行（与 Authorizer.Resolve 同一个快照，
// 见 Search 的注释）。代价是等待者会**持有一个连接**等领头者回源；换来的是
// "可见性判定与结果集同快照"这条更强的正确性保证。
func (a *App) searchWithCache(ctx context.Context, tx Tx, vis domain.VisibilityFilter, spec domain.SearchSpec) (searchOutcome, error) {
	if a.cache == nil {
		res, err := tx.Models().SearchVisible(ctx, vis, spec)
		return searchOutcome{res: res, start: noSnapshotStart}, err
	}
	key := searchCacheKeyFor(vis, spec)
	now := a.clock.Now()
	fac, facetOK := a.cache.lookup(key, now)
	if facetOK {
		snap, snapOK := a.snapshots.lookup(key, now)
		if !snapOK {
			// 快照不在但聚合还在：那是 §10 就能回答的问题（列表实时查，数字来自缓存）。
			return a.searchListOnly(ctx, tx, vis, spec, fac)
		}
		out, hit, err := a.pageFromSnapshot(ctx, tx, vis, spec, fac, snap)
		if err != nil {
			return searchOutcome{}, err
		}
		if hit {
			return out, nil
		}
		// 有 id 取不回：快照已经与可见集对不上了（§11.2 第 4 步）。删掉它并按未命中回源，
		// 回源那一笔会顺手重建两份缓存——保守但正确，且只付一次代价。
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
	// 1) 快照。构建失败或"太大不值得存"时返回 nil，退路见函数末尾。
	if snap = a.buildIDSnapshot(ctx, tx, vis, spec, now); snap != nil {
		// 2) 分面单独查：它与列表无关，未命中该付就付；命中路径则完全不发（§10 的缓存）。
		facets, ferr := tx.Models().FacetsVisible(ctx, vis, spec)
		if ferr != nil {
			return searchOutcome{}, ferr
		}
		fac = facetSnapshot{total: len(snap.ids), facets: facets, storedAt: now}

		// 3) 用快照出页：定位下标（§11.3 的 offset 提示 + (updatedAt,id) 核对）→ 切首页窗口 → 回表。
		page, hit, herr := a.pageFromSnapshot(ctx, tx, vis, spec, fac, *snap)
		if herr != nil {
			return searchOutcome{}, herr
		}
		if hit {
			// 两份缓存**一起**发布，且都在快照**可用之后**：若先写分面再建快照，中间的窗口里
			// 并发请求会"分面命中、快照未就绪"→ 各自退回只查列表（实测 10 并发首请求因此
			// 变成 10 次列表查询），单飞就漏了。
			a.snapshots.store(key, *snap)
			a.cache.store(key, fac)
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
