package perf

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// AppRunner 通过**真实应用层**（app.App.Search）执行与 Runner 相同的用例。
//
// 为什么需要第二个 runner：块 1/2 的 Runner 刻意绕开 app.App，只测仓储 SQL
// （见 workload.go 顶部：排除 Parse/Resolve 这些纯内存或固定开销）。而块 3 的被测对象
// 恰恰是 **app 层的「分面+总数」缓存**——缓存键、命中路径（只查列表）、TTL、代次失效
// 都在 app 层（internal/app/searchcache.go）。绕开 app 就永远 100% 未命中。
//
// 两个 runner 共用同一份 Cases()/Request（同一份数据集与同一组请求），所以数字可比：
// 差别只在"是否经过 app 层与缓存"。
type AppRunner struct {
	App   *app.App
	Store app.Store
	Meta  *Meta
	// Principal 是被测主体（viewer，属于 GroupTrusted）。
	Principal domain.Principal
	PageSize  int
	// Ungrouped 为 true 时按 `?grouped=false` 跑（逐版本）。
	Ungrouped bool
	// Interval 是两个样本之间的间隔（只对并发 1 有意义）：TTL/SWR 实验要在测量窗口里
	// 真正跨过 TTL 到期点，而命中只要几毫秒——不拉开间隔就永远测不到到期。
	Interval time.Duration
	// Warn 允许调用方注入日志。
	Warn func(format string, args ...any)
}

// appTarget 是一个已解析的用例：请求参数 + 深翻页的游标（准备阶段算出，不计时）。
type appTarget struct {
	req    app.SearchRequest
	kind   Kind
	prefix string
	types  []domain.TagType
	cursor string
}

func (r *AppRunner) pageSize() int {
	if r.PageSize > 0 {
		return r.PageSize
	}
	return PageSize
}

// prepare 把 Case 解析成 app.SearchRequest（联想单独走 App.Suggest）。
func (r *AppRunner) prepare(c Case) (appTarget, error) {
	req := c.Build(r.Meta)
	if c.Kind == KindSuggest {
		limit := req.Limit
		if limit <= 0 {
			limit = r.pageSize()
		}
		return appTarget{kind: KindSuggest, prefix: req.Prefix, types: req.Types, req: app.SearchRequest{Limit: limit}}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = r.pageSize()
	}
	return appTarget{kind: c.Kind, req: app.SearchRequest{
		Query:     req.Query,
		Filters:   req.Filters,
		Limit:     limit,
		Ungrouped: r.Ungrouped,
	}}, nil
}

// once 执行一次请求（计时区间就是它）。
func (r *AppRunner) once(ctx context.Context, t appTarget) error {
	if t.kind == KindSuggest {
		_, err := r.App.Suggest(ctx, r.Principal, t.prefix, t.types, t.req.Limit)
		return err
	}
	req := t.req
	req.Cursor = t.cursor
	_, err := r.App.Search(ctx, r.Principal, req)
	return err
}

// cursorFor 用 NextCursor 逐页前进到第 Page 页（不计时；真实客户端也是从上一页拿游标）。
func (r *AppRunner) cursorFor(ctx context.Context, c Case, t appTarget) (string, error) {
	if c.Page <= 1 {
		return "", nil
	}
	cursor := ""
	for page := 1; page < c.Page; page++ {
		req := t.req
		req.Cursor = cursor
		res, err := r.App.Search(ctx, r.Principal, req)
		if err != nil {
			return "", err
		}
		if res == nil || res.NextCursor == "" {
			return "", nil
		}
		cursor = res.NextCursor
	}
	return cursor, nil
}

// Run 与 Runner.Run 同形：先定位游标（不计时），再以给定并发采集 iterations 个样本。
//
// 额外返回 per-sample 延迟（毫秒），供块 3 观察"首次未命中 → 后续命中"与跨 TTL 的回源尖峰；
// 并发>1 时样本顺序只是完成顺序，不代表稳定时序。
func (r *AppRunner) Run(ctx context.Context, c Case, concurrency, iterations int) (Summary, []float64, error) {
	t, err := r.prepare(c)
	if err != nil {
		return Summary{}, nil, err
	}
	cursor, err := r.cursorFor(ctx, c, t)
	if err != nil {
		return Summary{}, nil, err
	}
	t.cursor = cursor
	if concurrency <= 0 {
		concurrency = 1
	}
	if iterations <= 0 {
		iterations = 100
	}
	if concurrency > iterations {
		concurrency = iterations
	}

	var (
		mu    sync.Mutex
		lats  []time.Duration
		order []float64
		errs  int
		next  atomic.Int64
		wg    sync.WaitGroup
	)
	started := time.Now()
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]time.Duration, 0, iterations/concurrency+1)
			localOrder := make([]float64, 0, iterations/concurrency+1)
			localErrs := 0
			for {
				if int(next.Add(1)) > iterations {
					break
				}
				t0 := time.Now()
				err := r.once(ctx, t)
				d := time.Since(t0)
				if err != nil {
					localErrs++
				} else {
					local = append(local, d)
					localOrder = append(localOrder, float64(d.Microseconds())/1000.0)
				}
				// 间隔在计时之外：TTL/SWR 实验要跨过到期点，但不能把 sleep 算进延迟。
				if r.Interval > 0 && int(next.Load()) < iterations {
					time.Sleep(r.Interval)
				}
			}
			mu.Lock()
			lats = append(lats, local...)
			order = append(order, localOrder...)
			errs += localErrs
			mu.Unlock()
		}()
	}
	wg.Wait()
	wall := time.Since(started)
	if errs > 0 && r.Warn != nil {
		r.Warn("perf: 用例 %s 有 %d 次失败（不计入延迟样本）", c.Name, errs)
	}
	target := TargetP95
	if c.Kind == KindResolveOnly {
		target = 0
	}
	return Summarize(c.Name, lats, errs, wall, target), order, nil
}

// Warmup 打若干轮代表用例，用来填缓存（块 3 的"稳态"前提）。
func (r *AppRunner) Warmup(ctx context.Context, iterations int) error {
	if iterations <= 0 {
		return nil
	}
	reps := map[string]bool{"facet_only": true, "kw_cjk_bigram": true, "page_1": true, "suggest": true}
	for round := 0; round < iterations; round++ {
		for _, c := range Cases() {
			if !reps[c.Name] {
				continue
			}
			t, err := r.prepare(c)
			if err != nil {
				return err
			}
			cursor, err := r.cursorFor(ctx, c, t)
			if err != nil {
				return err
			}
			t.cursor = cursor
			if err := r.once(ctx, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// HeadFallbackCount 返回适配器侧「回退集太大 ⇒ 整条请求退回现算」的累计次数。
//
// 这是**压测里看清"物化组头有没有真的生效"**的唯一信号：退回现算是正确但慢 1.6–3 倍的
// 路径，既不报错也不出现在响应里（ADR 0008）。适配器不支持时返回 0。
func (r *AppRunner) HeadFallbackCount() int64 {
	type counter interface{ HeadFallbackCount() int64 }
	if c, ok := r.Store.(counter); ok {
		return c.HeadFallbackCount()
	}
	return 0
}

// CacheStats 透出 app 层的缓存计数（hits/misses/evictions/bytes）。
func (r *AppRunner) CacheStats() (hits, misses, evictions, bytes int64) {
	if r.App == nil {
		return 0, 0, 0, 0
	}
	return r.App.CacheStats()
}

// AppPrincipal 由数据集摘要构造被测主体（viewer + GroupTrusted）。
func AppPrincipal(m *Meta) domain.Principal {
	return domain.Principal{
		UserID:   m.PrimaryUser,
		Username: "bench-viewer",
		Role:     domain.RoleViewer,
		Active:   true,
		Groups:   []domain.GroupID{m.GroupID},
	}
}

// ProbeResult 是一次检索的可比较摘要（用于验证"代次失效后数字更新"）。
type ProbeResult struct {
	Total    int            // TotalEstimate
	FacetSum int64          // 各类型分面计数之和（徽标数字的指纹）
	Items    int            // 当页条目数
	FirstID  domain.ModelID // 首条模型 ID（用于挑一个可见模型去改标签）
}

// Probe 执行一次检索并返回摘要（不参与计时统计）。
func (r *AppRunner) Probe(ctx context.Context, c Case) (ProbeResult, error) {
	t, err := r.prepare(c)
	if err != nil {
		return ProbeResult{}, err
	}
	cursor, err := r.cursorFor(ctx, c, t)
	if err != nil {
		return ProbeResult{}, err
	}
	t.cursor = cursor
	req := t.req
	req.Cursor = t.cursor
	res, err := r.App.Search(ctx, r.Principal, req)
	if err != nil {
		return ProbeResult{}, err
	}
	if res == nil {
		return ProbeResult{}, nil
	}
	out := ProbeResult{Total: res.TotalEstimate, Items: len(res.Items)}
	for _, typ := range domain.FacetTypes {
		for _, fc := range res.Facets.ForType(typ) {
			out.FacetSum += int64(fc.Count)
		}
	}
	if len(res.Items) > 0 {
		out.FirstID = res.Items[0].ID
	}
	return out, nil
}

// SnapshotStats 透出 app 层的**代表 id 快照**缓存计数（设计稿 §11，与分面/总数缓存分开计数）。
func (r *AppRunner) SnapshotStats() (hits, misses, evictions, bytes int64) {
	if r.App == nil {
		return 0, 0, 0, 0
	}
	return r.App.SnapshotStats()
}

// SWRStats 透出 stale-while-revalidate 的三个计数（设计稿 §12.3，与两份缓存计数分开）。
func (r *AppRunner) SWRStats() (staleServed, backgroundRefreshes, backgroundErrors int64) {
	if r.App == nil {
		return 0, 0, 0
	}
	return r.App.CacheSWRStats()
}

// RawSearch 执行一次任意查询并返回总数（keysweep：多键淘汰实验用，不参与用例判定）。
//
// 与 Probe 的区别：不取游标、不解析 Case，直接给 (query, filters, limit)，
// 这样一次进程内可以构造十几个互不相同的缓存键。
func (r *AppRunner) RawSearch(ctx context.Context, query string, filters domain.Filters, limit int) (int, error) {
	if limit <= 0 {
		limit = r.pageSize()
	}
	res, err := r.App.Search(ctx, r.Principal, app.SearchRequest{
		Query:     query,
		Filters:   filters,
		Limit:     limit,
		Ungrouped: r.Ungrouped,
	})
	if err != nil {
		return 0, err
	}
	if res == nil {
		return 0, nil
	}
	return res.TotalEstimate, nil
}
