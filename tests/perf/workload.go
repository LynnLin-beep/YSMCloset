package perf

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

// 负载定义：一组固定命名的用例，覆盖设计稿 §10 要求的全部查询形状。
//
// 每个用例都走与 internal/app.Search 相同的库内路径：
//
//	WithTx → Identities.GroupsOfUser → Settings.Epochs → Models.SearchVisible
//
// 有意不复用 app.App：那会引入 authorizer + planner 的全套装配，而这里要测的是 SQL
// 与索引。被排除的两步（Parse、游标编解码）是纯内存计算；Resolve 两步单独有
// resolve_only 用例，便于把固定开销从检索成本里剔出来。

// PageSize 是基准用的页大小（设计稿 DefaultLimit = 50）。
const PageSize = 50

// TargetP95 是设计稿 §10 的验收上限：关键词＋分面 p95 ≤ 300 ms。
const TargetP95 = 300 * time.Millisecond

// Kind 区分检索、联想与只做可见性解析。
type Kind int

const (
	KindSearch Kind = iota
	KindSuggest
	KindResolveOnly
)

// Request 是一个用例在给定数据集上的具体请求。
type Request struct {
	Query   string
	Filters domain.Filters
	Types   []domain.TagType // 仅联想使用
	Prefix  string           // 仅联想使用
	Limit   int
}

// Case 是一个命名负载用例。
type Case struct {
	Name string
	// Note 在报告里解释这个用例代表什么真实操作。
	Note string
	Kind Kind
	// Page >1 表示测「深翻页」：先用游标走到第 Page 页，再只对该页计时。
	Page int
	// Build 从数据集摘要构造请求（标签 ID 来自实际落库的 ID）。
	Build func(m *Meta) Request
}

// Cases 返回基准用例全集（顺序稳定，报告按此顺序排列）。
//
// 阈值口径：设计稿只对「关键词＋分面」给出 p95 ≤ 300 ms。这里对**全部检索与联想
// 用例**都套用 300 ms——分面计数在每个检索请求里都会执行，没有哪个检索用例是
// 「可以慢」的；resolve_only 不计入判定（它是固定开销，不是检索目标）。
func Cases() []Case {
	return []Case{
		{
			Name: "kw_ascii_prefix", Note: "纯关键词：ASCII 词前缀（mik*）",
			Build: func(m *Meta) Request { return Request{Query: "mik", Limit: PageSize} },
		},
		{
			Name: "kw_ascii_word", Note: "纯关键词：完整 ASCII 词（sakura）",
			Build: func(m *Meta) Request { return Request{Query: "sakura", Limit: PageSize} },
		},
		{
			Name: "kw_cjk_bigram", Note: "纯关键词：CJK 多字（初音ミク）走二元组字面路径",
			Build: func(m *Meta) Request { return Request{Query: "初音ミク", Limit: PageSize} },
		},
		{
			Name: "kw_cjk_single", Note: "纯关键词：CJK 单字（狐）走 1-gram 路径",
			Build: func(m *Meta) Request { return Request{Query: "狐", Limit: PageSize} },
		},
		{
			Name: "kw_no_hit", Note: "纯关键词：无命中，验证空结果仍付出分面/计数固定成本",
			Build: func(m *Meta) Request { return Request{Query: "zzzznohit", Limit: PageSize} },
		},
		{
			Name: "facet_only", Note: "无关键词无筛选：全可见集，5 个分面计数的最重形态",
			Build: func(m *Meta) Request { return Request{Limit: PageSize} },
		},
		{
			Name: "kw_plus_1facet", Note: "关键词＋1 个分面（作者）",
			Build: func(m *Meta) Request {
				return Request{
					Query:   "sakura",
					Filters: domain.Filters{Author: []domain.TagID{m.Authors[0]}},
					Limit:   PageSize,
				}
			},
		},
		{
			Name: "kw_plus_2facet", Note: "关键词＋2 个分面（作者×评级）",
			Build: func(m *Meta) Request {
				return Request{
					Query: "mik",
					Filters: domain.Filters{
						Author: []domain.TagID{m.Authors[1]},
						Rating: []domain.TagID{m.Ratings[0]},
					},
					Limit: PageSize,
				}
			},
		},
		{
			Name: "facet_3types", Note: "无关键词＋3 个分面（作者×作品×角色），最重的分面组合",
			Build: func(m *Meta) Request {
				return Request{
					Filters: domain.Filters{
						Author:    []domain.TagID{m.Authors[2]},
						Work:      []domain.TagID{m.Works[3]},
						Character: []domain.TagID{m.Characters[4], m.Characters[5]},
					},
					Limit: PageSize,
				}
			},
		},
		{
			Name: "page_1", Note: "首页（无筛选），游标为空",
			Page:  1,
			Build: func(m *Meta) Request { return Request{Limit: PageSize} },
		},
		{
			Name: "page_10", Note: "深翻页第 10 页（offset ≈ 450），游标续页",
			Page:  10,
			Build: func(m *Meta) Request { return Request{Limit: PageSize} },
		},
		{
			Name: "page_100", Note: "深翻页第 100 页（offset ≈ 4950），游标续页最坏形态",
			Page:  100,
			Build: func(m *Meta) Request { return Request{Limit: PageSize} },
		},
		{
			Name: "page_100_keyword", Note: "深翻页第 100 页 + 关键词（sakura），游标与关键词同时生效",
			Page:  100,
			Build: func(m *Meta) Request { return Request{Query: "sakura", Limit: PageSize} },
		},
		{
			Name: "suggest", Kind: KindSuggest,
			Note:  "标签联想：ASCII 前缀 sak，跨全类型",
			Build: func(m *Meta) Request { return Request{Prefix: "sak", Limit: 20} },
		},
		{
			Name: "suggest_cjk", Kind: KindSuggest,
			Note:  "标签联想：CJK 前缀 桜",
			Build: func(m *Meta) Request { return Request{Prefix: "桜", Limit: 20} },
		},
		{
			Name: "resolve_only", Kind: KindResolveOnly,
			Note:  "只做可见性解析（GroupsOfUser + Epochs），衡量检索之外的固定开销（不参与达标判定）",
			Build: func(m *Meta) Request { return Request{} },
		},
	}
}

// Runner 在一个已灌好数据的基准库上执行用例。
type Runner struct {
	DB       *mariadb.DB
	Meta     *Meta
	PageSize int
	// Ungrouped 为 true 时按 `?grouped=false` 跑（逐版本，不做组收敛）。
	//
	// 为什么用反向布尔：零值必须是「默认收敛」，否则任何忘记赋值的构造点都会静默
	// 退化成逐版本（与 domain.SearchSpec.Ungrouped 同一个理由，见该字段注释）。
	Ungrouped bool
	// Warn 允许调用方注入日志（CLI 打进度、测试打 t.Log）。
	Warn func(format string, args ...any)
}

// HeadFallbackCount 是适配器侧"回退集太大 ⇒ 整条请求退回现算"的累计次数。
//
// 暴露给压测的意义：物化组头路径是否真的生效，只能靠这个计数看出来 —— 退回现算是
// **正确但慢**的路径，既不报错也不进响应。把它按用例打出来，"这条 SQL 就是这么慢"
// 和"快路径根本没走到"才分得开（ADR 0008）。
func (r *Runner) HeadFallbackCount() int64 {
	if r == nil || r.DB == nil {
		return 0
	}
	return r.DB.HeadFallbackCount()
}

// target 是「已解析」的用例：把 Request 变成持久层能直接用的参数。
// 单独落地是为了让计时循环里不再有任何解析开销。
type target struct {
	kind   Kind
	spec   domain.SearchSpec
	prefix []string // [prefix, types..., limit] 已在 suggest 分支里分别取出
	types  []domain.TagType
	limit  int
}

func (r *Runner) pageSize() int {
	if r.PageSize > 0 {
		return r.PageSize
	}
	return PageSize
}

// prepare 把 Case 解析成 target（调用真实解析器，保证负载与线上词法一致）。
//
// 组收敛开关也经解析器进入 SearchSpec（domain.WithUngrouped），而不是解析完再改
// spec：那会让"列表条数/分面/游标"各自推导一遍收敛语义。
func (r *Runner) prepare(c Case) (target, error) {
	req := c.Build(r.Meta)
	parser := search.NewParser()
	spec, err := parser.Parse(req.Query, req.Filters, req.Limit, domain.WithUngrouped(r.Ungrouped))
	if err != nil {
		return target{}, fmt.Errorf("perf: parse %q: %w", req.Query, err)
	}
	return target{
		kind:   c.Kind,
		spec:   spec,
		types:  req.Types,
		limit:  req.Limit,
		prefix: []string{req.Prefix},
	}, nil
}

// vis 在事务内解析可见性（与 internal/policy.Evaluator.Resolve 等价的两步）。
func (r *Runner) vis(ctx context.Context, tx app.Tx) (domain.VisibilityFilter, error) {
	groups, err := tx.Identities().GroupsOfUser(ctx, r.Meta.PrimaryUser)
	if err != nil {
		return domain.VisibilityFilter{}, err
	}
	policyEpoch, catalogEpoch, err := tx.Settings().Epochs(ctx)
	if err != nil {
		return domain.VisibilityFilter{}, err
	}
	return domain.VisibilityFilter{
		UserID:       r.Meta.PrimaryUser,
		Role:         domain.RoleViewer,
		GroupIDs:     groups,
		PolicyEpoch:  policyEpoch,
		CatalogEpoch: catalogEpoch,
	}, nil
}

// once 执行一次完整请求（一次事务），返回错误。
func (r *Runner) once(ctx context.Context, t target, after *domain.CursorPosition) error {
	return r.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		vis, err := r.vis(ctx, tx)
		if err != nil {
			return err
		}
		switch t.kind {
		case KindResolveOnly:
			return nil
		case KindSuggest:
			_, err := tx.Models().SuggestVisible(ctx, vis, t.prefix[0], t.types, t.limit)
			return err
		default:
			s := t.spec
			s.After = after
			_, err := tx.Models().SearchVisible(ctx, vis, s)
			return err
		}
	})
}

// cursorFor 计算深翻页需要的游标（第 Page 页第一行的位置）。
//
// 这一步不计时：真实客户端是从上一页的 NextCursor 直接拿到位置的，不需要重走。
// 这里为了可重复，用相同排序重放进位；代价只落在准备阶段。
func (r *Runner) cursorFor(ctx context.Context, c Case, t target) (*domain.CursorPosition, error) {
	if c.Page <= 1 || t.kind != KindSearch {
		return nil, nil
	}
	var after *domain.CursorPosition
	for page := 1; page < c.Page; page++ {
		var next *domain.CursorPosition
		err := r.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			vis, err := r.vis(ctx, tx)
			if err != nil {
				return err
			}
			s := t.spec
			s.After = after
			res, err := tx.Models().SearchVisible(ctx, vis, s)
			if err != nil {
				return err
			}
			if len(res.Items) <= s.Limit {
				return nil
			}
			last := res.Items[s.Limit-1]
			next = &domain.CursorPosition{
				UpdatedAtMicro: last.UpdatedAt.UTC().UnixMicro(),
				ModelID:        last.ID,
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if next == nil {
			// 数据不足这么多页：退化为空游标（Run 会把实际样本数写进报告）。
			return nil, nil
		}
		after = next
	}
	return after, nil
}

// Warmup 跑 iterations 轮混合请求并丢弃结果（设计稿要求「预热后」再测）。
//
// 预热要覆盖到不同 SQL 形状：只热一个用例，其余用例的执行计划缓存与缓冲页仍是冷的。
// 这里每轮打 4 个代表用例（可见集全扫、CJK 词元、首页排序、联想）。
func (r *Runner) Warmup(ctx context.Context, iterations int) error {
	if iterations <= 0 {
		return nil
	}
	reps := map[string]bool{"facet_only": true, "kw_cjk_bigram": true, "page_1": true, "suggest": true}
	type prepared struct {
		c Case
		t target
	}
	var list []prepared
	for _, c := range Cases() {
		if !reps[c.Name] {
			continue
		}
		t, err := r.prepare(c)
		if err != nil {
			return err
		}
		list = append(list, prepared{c: c, t: t})
	}
	for round := 0; round < iterations; round++ {
		for _, p := range list {
			after, err := r.cursorFor(ctx, p.c, p.t)
			if err != nil {
				return err
			}
			if err := r.once(ctx, p.t, after); err != nil {
				return err
			}
		}
	}
	return nil
}

// Run 执行一个用例：先定位游标（不计时），再以给定并发采集 iterations 个样本。
func (r *Runner) Run(ctx context.Context, c Case, concurrency, iterations int) (Summary, error) {
	t, err := r.prepare(c)
	if err != nil {
		return Summary{}, err
	}
	if c.Kind == KindSuggest && r.pageSize() > 0 && t.limit <= 0 {
		t.limit = r.pageSize()
	}
	after, err := r.cursorFor(ctx, c, t)
	if err != nil {
		return Summary{}, err
	}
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
		mu   sync.Mutex
		lats []time.Duration
		errs int
		next atomic.Int64
		wg   sync.WaitGroup
	)
	started := time.Now()
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]time.Duration, 0, iterations/concurrency+1)
			localErrs := 0
			for {
				if int(next.Add(1)) > iterations {
					break
				}
				t0 := time.Now()
				err := r.once(ctx, t, after)
				d := time.Since(t0)
				if err != nil {
					localErrs++
					continue
				}
				local = append(local, d)
			}
			mu.Lock()
			lats = append(lats, local...)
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
		// 固定开销用例不参与达标判定，但仍给出数字。
		target = 0
	}
	return Summarize(c.Name, lats, errs, wall, target), nil
}

// RunAll 顺序执行全部用例，返回汇总。
func (r *Runner) RunAll(ctx context.Context, concurrency, iterations int) ([]Summary, error) {
	out := make([]Summary, 0, len(Cases()))
	for _, c := range Cases() {
		s, err := r.Run(ctx, c, concurrency, iterations)
		if err != nil {
			return out, fmt.Errorf("perf: 用例 %s: %w", c.Name, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// runOnce 在默认并发（1）下把用例跑到一次，仅用于预热与 EXPLAIN 采样。
func (r *Runner) runOnce(ctx context.Context, c Case) error {
	t, err := r.prepare(c)
	if err != nil {
		return err
	}
	after, err := r.cursorFor(ctx, c, t)
	if err != nil {
		return err
	}
	return r.once(ctx, t, after)
}

// VisibleTotal 返回「空关键词、空筛选」一页检索里的 TotalEstimate，即当前主体的
// 全可见集大小。它走的是与线上一致的 countVisible 路径，因此不会与检索口径漂移。
func VisibleTotal(ctx context.Context, db *mariadb.DB, meta *Meta) (int, error) {
	return VisibleTotalMode(ctx, db, meta, false)
}

// VisibleTotalMode 同 VisibleTotal，但可以指定逐版本口径（ungrouped=true 等价于
// `?grouped=false`）。有组库上「收敛后总数」与「逐版本总数」的比值就是收敛倍数，
// 报告里用它证明"分组真的生效了"，而不是只信 gen 打印的组数。
func VisibleTotalMode(ctx context.Context, db *mariadb.DB, meta *Meta, ungrouped bool) (int, error) {
	var total int
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		vis, err := (&Runner{Meta: meta}).vis(ctx, tx)
		if err != nil {
			return err
		}
		res, err := tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 1, Ungrouped: ungrouped})
		if err != nil {
			return err
		}
		total = res.TotalEstimate
		return nil
	})
	return total, err
}
