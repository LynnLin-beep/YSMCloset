package ingest

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件是历史数据回填（设计稿 §3.3）：把引入版本组之前入库、group_id 仍为 NULL
// 的模型补上组归属。
//
// 为什么是**显式命令**（`ysmcloset backfill-groups`）而不是启动时自动跑：
// 「group_id IS NULL AND group_locked = 0」对无版本号的模型永远成立（它们本就不该
// 入组），启动自动回填会每次重扫全表并重写这批行，永远收敛不了。
// 显式命令让"大库上一次全表重写"成为一次有意的运维动作，而不是每次启动的固定成本。
//
// 没有持久游标：每次运行都从**最小的来源 ID** 重新开始（见 nextSources）。
// `--limit` 只限制单次工作量（例如先跑一小批看效果），**不能**"接着上次继续"——
// 它总是重做最前面的那一段，永远推进不到表尾。要处理完大库就把它跑完整一遍。

// defaultBackfillBatch 是缺省批量（设计稿 §3.3 的"每批 500"）。
const defaultBackfillBatch = 500

// BackfillOptions 是回填参数。
type BackfillOptions struct {
	// Batch 是每批处理的来源数（一批一个事务）；<= 0 取 500。
	Batch int
	// Limit 是本次最多处理多少个模型（0 = 不限）。
	//
	// 只限制单次工作量，不是"断点续跑"：每次运行都从最小来源 ID 重新开始，
	// 所以 `--limit N` 反复执行会反复处理同一批前缀，无法推进到表尾。
	Limit int
	// DryRun 只统计不写库（预演）。
	DryRun bool
}

// withDefaults 补齐缺省值（负数按"不限"处理：调大库的人不会因为 -1 拿到一个诡异的空跑）。
func (o BackfillOptions) withDefaults() BackfillOptions {
	if o.Batch <= 0 {
		o.Batch = defaultBackfillBatch
	}
	if o.Limit < 0 {
		o.Limit = 0
	}
	return o
}

// BackfillResult 是一次回填的统计。
//
// 恒有 Scanned == Assigned + Detached + Failed（Skipped 是"来源没有模型"，不计入处理条数）。
type BackfillResult struct {
	// Scanned 是处理过的模型数（含失败的）。
	Scanned int `json:"scanned"`
	// Assigned 是写入了组归属的条数（有版本号）。
	Assigned int `json:"assigned"`
	// Detached 是解除归属（无版本号）的条数。
	Detached int `json:"detached"`
	// Groups 是本次涉及的**不同组键**数。
	Groups int `json:"groups"`
	// Skipped 是没有对应模型的来源数。
	Skipped int `json:"skipped"`
	// Failed 是分组失败的条数（已记 warning；分组是派生动作，不中断回填）。
	Failed int `json:"failed"`
	// Duration 是本次耗时。
	Duration time.Duration `json:"durationNs"`
}

// BackfillGroups 全表回填组归属：按来源 ID 升序分批，逐条调用与 ingest 相同的
// groupAssignment 判定后写库。可重复执行（幂等：同一批数据反复跑收敛到同一结果）。
//
// 游标只活在**单次调用内部**：下一次运行仍从最小来源 ID 开始，没有持久化的断点。
// 因此 `--limit` 不能用来分多次跑完一个库（见 BackfillOptions.Limit）。
//
// 枚举走来源而不是模型：冻结端口里没有"扫 group_id IS NULL 的 models"的方法，
// 持久层不在本任务写作用域内；而组键本来就由来源相对路径算出（与 ingest 同源），
// 从来源枚举既拿得到名字，也顺带覆盖了"来源在、模型也在"的全部历史行。
// 代价是每次回填把全部来源读进内存（ListByRoot 没有分页参数），
// 20k 量级是几十 MB 以内的确定性开销；更大的库应先在持久层补一个分页扫描端口。
func (i *Ingester) BackfillGroups(ctx context.Context, opt BackfillOptions) (BackfillResult, error) {
	opt = opt.withDefaults()
	started := time.Now()
	res := BackfillResult{}
	if i.Store == nil {
		return res, errors.New("ingest: backfill needs a store")
	}

	sources, err := i.allSources(ctx)
	if err != nil {
		return res, err
	}

	keys := make(map[string]struct{})
	var cursor domain.SourceID
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if opt.Limit > 0 && res.Scanned >= opt.Limit {
			break
		}
		page := nextSources(sources, cursor, opt.Batch)
		if len(page) == 0 {
			break
		}
		cursor = page[len(page)-1].ID
		if err := i.backfillPage(ctx, opt, page, &res, keys); err != nil {
			return res, err
		}
	}
	res.Groups = len(keys)
	res.Duration = time.Since(started)
	return res, nil
}

// backfillPage 在一批一个事务里处理一页来源。
func (i *Ingester) backfillPage(ctx context.Context, opt BackfillOptions, page []domain.Source, res *BackfillResult, keys map[string]struct{}) error {
	now := domain.Time(i.Clock.Now())
	// 统计只在回调用**局部**变量累加，提交成功后再并入 res。
	//
	// 为什么不能直接 `res.X++`：WithTx 遇 1213（死锁）/1205（锁等待超时）会整段重跑
	// 回调（见 mariadb.WithTx：InnoDB 已回滚整个事务，事务内重试单条语句没有意义）。
	// 直接累加调用方持有的 res，每次重跑就会把同一批再数一遍——库里 2 个模型、
	// 运维看到"处理 4 条"。局部变量随每次尝试重置，重跑后自然只等于一次的量。
	//
	// res.Groups 不在此列：它由 len(keys) 算出、且 keys 是幂等的集合加入，
	// 重跑不会把组数翻倍（同一个组键加两次仍是 1）。
	//
	// 变量声明在**回调内**而不是外面：重跑时它必须重新从零开始，声明在闭包外等于
	// 把"上一次尝试的数"带进下一次（实测写成外面时 Scanned 正好翻倍）。
	var stats backfillStats
	err := i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		s := backfillStats{keys: make(map[string]struct{})}
		for _, src := range page {
			// Limit 是"整次运行"的上限：本页已计入 res 的条数 + 本轮累计。
			// 重跑时 s 归零、res 不变，判定仍等于真实的累计进度。
			if opt.Limit > 0 && res.Scanned+s.scanned >= opt.Limit {
				// 用 break 而不是 return nil：达到上限是**正常结束**，必须走到循环后的
				// `stats = s`。早退会跳过统计交付——res 全为 0（Groups 却由 key 算出、有值，
				// 自相矛盾），外层 `res.Scanned >= opt.Limit` 也就永不成立，--limit 退化成
				// "每页各处理 limit 条"，整库照样被跑完。
				break
			}
			m, err := tx.Models().BySource(ctx, src.ID)
			switch {
			case errors.Is(err, domain.ErrNotFound):
				// 来源已登记但还没 ingest：回填只补"模型已经存在"的行。
				s.skipped++
				continue
			case err != nil:
				return err
			}

			key, title, label, versionSort, nameErr := groupAssignment(&src)
			if nameErr != nil {
				i.log().WarnContext(ctx, "backfill: cannot derive group key", "model", m.ID, "source", src.ID, "err", nameErr)
			}

			if opt.DryRun {
				s.scanned++
				if key != "" {
					s.assigned++
					s.keys[key] = struct{}{}
				} else {
					s.detached++
				}
				continue
			}

			if err := tx.Models().AssignGroup(ctx, m.ID, key, title, label, versionSort, now); err != nil {
				// 派生动作失败不中断回填（裁决 5）：记 warning 并继续，最后用 Failed 汇总。
				s.scanned++
				s.failed++
				i.log().WarnContext(ctx, "backfill: assign group failed",
					"model", m.ID, "source", src.ID, "groupKey", key, "err", err)
				continue
			}
			s.scanned++
			if key != "" {
				s.assigned++
				s.keys[key] = struct{}{}
			} else {
				s.detached++
			}
		}
		// 成功离开回调前交付本轮统计：赋值不是自增，重跑时用新的一轮覆盖。
		// **所有**成功路径都必须经过这里（包括达到 --limit 的提前结束，它用 break 而不是
		// return），否则统计会被静默归零——见上面 Limit 判定处的注释。
		stats = s
		return nil
	})
	if err != nil {
		// 本批已整体回滚：这一批的局部计数不能算进结果（否则"统计"会说处理了
		// 一批根本没落库的数据）。
		return err
	}
	res.Scanned += stats.scanned
	res.Assigned += stats.assigned
	res.Detached += stats.detached
	res.Skipped += stats.skipped
	res.Failed += stats.failed
	for k := range stats.keys {
		keys[k] = struct{}{}
	}
	return nil
}

// allSources 枚举全部已登记来源并按 ID 升序排好（回填的稳定游标）。
//
// 包含 missing 状态的来源：组归属是"名字"的属性，不以文件此刻在不在为前提；
// 少补这些行会让"来源暂时不可达"的模型在列表里永久失组。
func (i *Ingester) allSources(ctx context.Context) ([]domain.Source, error) {
	var out []domain.Source
	err := i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		roots, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		for _, root := range roots {
			list, err := tx.Sources().ListByRoot(ctx, root.ID)
			if err != nil {
				return err
			}
			out = append(out, list...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// nextSources 取 ID 严格大于 cursor 的前 n 条（按 ID 游标分批）。
//
// 用 ID 游标而不是下标：批量大小可调，但游标始终是"上一批最后一条的 ID"，
// 重复执行时的分批边界完全一致，失败重跑不需要记状态。
//
// cursor 只在一次 BackfillGroups 调用里推进，**不持久化**：每次运行的第一批
// 都是"ID 最小的那批"，所以分批边界可复现，但也意味着没有断点续跑。
func nextSources(all []domain.Source, cursor domain.SourceID, n int) []domain.Source {
	start := sort.Search(len(all), func(i int) bool { return all[i].ID > cursor })
	end := start + n
	if end > len(all) {
		end = len(all)
	}
	return all[start:end]
}

// backfillStats 是一页回填在**单次事务尝试**内的计数。
//
// 单独成类型（而不是在回调里散着声明 5 个变量）：它需要"每次尝试从零开始、成功才
// 交付"这条语义，用一个值整体覆盖比 5 个变量各自赋值更难写错（见 backfillPage）。
type backfillStats struct {
	scanned, assigned, detached, skipped, failed int
	keys                                         map[string]struct{}
}
