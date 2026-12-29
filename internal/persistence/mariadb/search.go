package mariadb

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// materializeHint 强制 MariaDB 物化派生表里的**可见集**，而不是把它合并回外层。
//
// 为什么需要：可见集同时含可见性谓词、关键词条件与分面条件，一旦被合并回外层，
// 优化器就有机会把半连接改成「逐行重算」——同一份 SQL 在 2,000 模���的库上会退化成
// 扫 9,836,916 行 / 955 ms，而在 50,000 模型的库上是 13 ms，计划选择随数据分布翻转。
// `LIMIT <最大无符号整数>` 是 MySQL/MariaDB 里表达「不合并这张派生表」的标准写法：
// 结果集不变（限制远大于任何真实基数），但优化器必须先把派生表物化出来。
//
// 实测（同一数据集、同一机器）：2,000 模型上 kw_plus_1facet 的分面查询
// 955 ms → 1.1 ms；50,000 模型上 facet_only 从 204 ms → 205 ms（无回退）。
const materializeHint = `LIMIT 18446744073709551615`

// groupKeyExpr 是组收敛的分组键：有组的按组，无组的每条自成一组。
//
// "model:<id>" 与 domain.ModelSummary.GroupKey 的未分组约定一致（ADR 0003 §3）：
// SQL 与 JSON 对"谁和谁是一组"给出同一个答案，未分组的历史数据不需要回填才能正确收敛。
const groupKeyExpr = `COALESCE(m.group_id, CONCAT('model:', m.id))`

// representativeKey 是「代表版本」的可排序打包键，配合 MIN() 在一个 GROUP BY 里选出代表行。
//
// 为什么打包而不是窗口函数：窗口版必须物化整个可见集、再按 (gk, version_sort…) 排序，
// `ORDER BY updated_at LIMIT` 因此失去提前停止能力（2 万模型实测 0.26 ms → 198 ms）。
// 打包键把「取最大版本号、同版本取最新、再同时间取最小 id」变成一次 MIN() 聚合，
// 只保留一个索引友好的 PK 回表（实测见 .superpowers/sdd/…/task-3-report.md）。
//
// 编码：两段各 19 位零填充的**补数**（INT64_MAX - x，x ≥ 0 ⇒ 仍是 19 位），再拼 id。
// 字符串比较是字典序，补数让"最大"变成"最小"，于是 MIN() 一次给出三级排序的结果：
//
//	MIN(补(version_sort) ‖ 补(updated_at) ‖ id)  ==  该组 version_sort 最大、
//	同值 updated_at 最大、再同值 id 最小的那一行（ADR 0003 §3 的完整规则）。
//
// id 从第 39 个字符开始（19 + 19）；两段定长，所以偏移是常量。
const representativeKey = `CONCAT(
			LPAD(9223372036854775807 - v.version_sort, 19, '0'),
			LPAD(9223372036854775807 - v.updated_at, 19, '0'),
			v.id)`

// representativeIDOffset 是 representativeKey 里 id 的起始位置（1 基）。
const representativeIDOffset = 39

// visibleSetOpts 描述派生可见集的投影形态。
type visibleSetOpts struct {
	// summary 为 true 时投影整行模型（列表条目）并连接组、已发布版本（取预览能力）；
	// 为 false 时只投影 id，供计数与分面聚合使用（省掉回表与两次 JOIN）。
	summary bool
	// materialize 为 true 时给派生表加物化提示（逐版本路径的分面聚合需要，
	// 见 materializeHint）。收敛路径的分组聚合本身就无法被合并，不需要它。
	materialize bool
}

// collapsedGroupsSQL 返回「按组收敛」的聚合派生表：每组一行（代表版本 id + 可见版本数）。
//
// 形状（ADR 0003 §3）：
//
//	SELECT gk, COUNT(*) AS version_count, MIN(<打包键>) 取出的代表 id
//	  FROM (<可见集，只投影 id/gk/version_sort/updated_at>) v
//	 GROUP BY gk
//
// 关键点：
//   - **可见性过滤先于收敛**：分组聚合的输入就是可见集，被 ACL 挡掉的版本既不参与
//     代表版本竞选，也不进 version_count；
//   - 只需要一次可见集扫描 + 一次哈希分组，没有额外的全量排序；
//   - 计数与分面只用到 rep_id，无需回表 models（见 visibleSetSQL 的 id-only 形态）。
func collapsedGroupsSQL(vis domain.VisibilityFilter, spec domain.SearchSpec, skip *domain.TagType) (string, []any) {
	where, args := searchWhere(vis, spec, skip)

	var b strings.Builder
	b.WriteString(`(SELECT v.gk AS gk, COUNT(*) AS version_count, SUBSTRING(MIN(` + representativeKey + `), ` +
		strconv.Itoa(representativeIDOffset) + `) AS rep_id
		  FROM (SELECT m.id AS id, ` + groupKeyExpr + ` AS gk,
		               m.version_sort AS version_sort, m.updated_at AS updated_at` + visibleFrom + `
		         WHERE ` + where + `) v
		 GROUP BY v.gk)`)
	return b.String(), args
}

// visibleSetSQL 构造「可见集（默认按组收敛）」派生表，返回含外层括号的 SQL 与参数。
//
// 收敛语义（ADR 0003 §3、设计稿 §4.1）：
//   - 可见性过滤先于收敛（见 collapsedGroupsSQL）；
//   - 游标、排序、LIMIT 都在这个派生表**之外**由调用方施加，因此分页按收敛后的行计算；
//   - 分面与总数复用同一份收敛集，列表条数与分面计数不会互相矛盾。
//
// 两种形态：
//   - summary：收敛 → 按 rep_id 主键回表取整行（STRAIGHT_JOIN 固定"先聚合后回表"的顺序）；
//   - id-only：只投影 rep_id，计数与分面用它，省掉回表与模型/组/版本三次 JOIN。
//
// spec.Ungrouped 为真时**完全不加收敛**（逐版本返回，兼容 ?grouped=false）：形状与
// 改动前的查询一致（ORDER BY updated_at + LIMIT 可提前停止），version_count 固定为 1
// ——逐版本模式下每行就是它自己，收敛信息没有意义，为它多扫一遍全量可见集不值得。
func visibleSetSQL(vis domain.VisibilityFilter, spec domain.SearchSpec, skip *domain.TagType, opts visibleSetOpts) (string, []any) {
	if spec.Ungrouped {
		where, args := searchWhere(vis, spec, skip)
		var b strings.Builder
		b.WriteString(`(SELECT `)
		if opts.summary {
			b.WriteString(modelRowColumns + `, COALESCE(pr.capabilities, '{}') AS capabilities`)
		} else {
			b.WriteString(`m.id`)
		}
		b.WriteString(`, 1 AS version_count` + visibleFrom)
		if opts.summary {
			// 只投影 m.id 时（计数/分面）不需要组表：那里没有 g.* 引用。
			b.WriteString(modelGroupsJoin)
			b.WriteString(`
			LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id`)
		}
		b.WriteString(` WHERE ` + where)
		if opts.materialize {
			b.WriteString(` ` + materializeHint)
		}
		b.WriteString(`)`)
		return b.String(), args
	}

	groups, args := collapsedGroupsSQL(vis, spec, skip)
	if !opts.summary {
		// rep_id 就是 id：计数与分面不需要回表。
		return `(SELECT grp.rep_id AS id FROM ` + groups + ` grp)`, args
	}

	var b strings.Builder
	b.WriteString(`(SELECT ` + modelRowColumns + `, COALESCE(pr.capabilities, '{}') AS capabilities,
			grp.version_count AS version_count
		  FROM ` + groups + ` grp
		  STRAIGHT_JOIN models m ON m.id = grp.rep_id
		  JOIN sources s ON s.id = m.source_id
		  LEFT JOIN model_groups g ON g.id = m.group_id
		  LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id)`)
	return b.String(), args
}

// hasGroupedModels 探测"库里是否已经有任何分组"（`models.group_id IS NOT NULL` 至少一行）。
//
// 用途：检索入口据此决定这一条请求是否值得做收敛（见 SearchVisible）。一次 EXISTS + LIMIT 1，
// 命中即返回：有分组时走 `idx_models_group_version` 的最左列（group_id），代价 O(1)；
// 完全没有分组时是一次索引全扫（只读索引页，不触表）。
func (r *modelRepo) hasGroupedModels(ctx context.Context) (bool, error) {
	var exists bool
	if err := r.q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL LIMIT 1)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("mariadb: probe model groups: %w", err)
	}
	return exists, nil
}

// SearchVisible 返回一页结果与分面（设计稿 §4.1）。两条读路径：
//
//   - **物化组头**（§14.2，默认）：resolveGroupHeads 用 is_group_head 索引取代表版本，
//     回退集 H 兜住"头不可见"的组；
//   - **现算收敛**（collapsedGroupsSQL，YSMCLOSET_GROUP_HEAD=0 或 H 过大时）：
//     改动前的唯一实现，保留为参考实现与退化路径。
//
// 两条路径**结果逐字段相等**是硬要求（§14.2 的正确性不变量），适配器层有同一数据集上的
// 对照用例（TestMaterializedHeadMatchesCollapsed）。
func (r *modelRepo) SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	if !spec.Ungrouped && !r.noGroupHead {
		res, ok, err := r.searchVisibleMaterialized(ctx, vis, spec)
		if err != nil {
			return nil, err
		}
		if ok {
			return res, nil
		}
	}
	return r.searchVisibleCollapsed(ctx, vis, spec)
}

// searchVisibleMaterialized 是物化组头形态的 SearchVisible。
//
// 与现算路径的关系：条目、总数都来自同一次 resolveGroupHeads（代表版本 + 可见计数），
// 整行按 id 回表（仍带可见性谓词，纵深防御），分面仍走 r.facets（那条路径本来就在
// 代表版本集合上聚合，与这里的代表集合按定义相同）。
//
// 返回 ok=false 表示"这条请求不适合物化路径"（H 过大，或按 id 回表少了行），
// 调用方退回现算。**绝不**在 ok=false 时返回部分结果。
func (r *modelRepo) searchVisibleMaterialized(ctx context.Context, vis domain.VisibilityFilter,
	spec domain.SearchSpec) (*domain.SearchResult, bool, error) {
	limit := normalizeLimit(spec.Limit)
	// limit+1：与现算路径同一条"多取一条判有没有下一页"的约定。
	heads, total, ok, err := r.resolveGroupHeads(ctx, vis, spec, spec.After, limit+1, !spec.SkipTotal)
	if err != nil || !ok {
		return nil, false, err
	}

	ids := make([]domain.ModelID, len(heads))
	counts := make(map[domain.ModelID]int32, len(heads))
	for i, h := range heads {
		ids[i] = h.id
		counts[h.id] = h.count
	}
	rows, err := r.scannedRowsByIDs(ctx, vis, ids)
	if err != nil {
		return nil, false, err
	}
	if len(rows) != len(ids) {
		// 同一事务快照下取不回某一行说明前提不成立（并发改了可见性/行被删）。
		// 这时宁可退回现算，也不返回"少一行"的页——少一行会被调用方当成末页。
		return nil, false, nil
	}
	for i := range rows {
		rows[i].versions = int(counts[rows[i].row.model.ID])
	}
	items, err := r.buildSummaries(ctx, rows)
	if err != nil {
		return nil, false, err
	}
	// SkipFacets 是缓存命中路径（§10.5）：分面由缓存层回填，这里一条分面查询都不发。
	var facets domain.Facets
	if !spec.SkipFacets {
		facets, err = r.facets(ctx, vis, spec)
		if err != nil {
			return nil, false, err
		}
	}
	return &domain.SearchResult{
		Items:         items,
		Facets:        facets,
		TotalEstimate: total,
		PolicyEpoch:   vis.PolicyEpoch,
	}, true, nil
}

// searchVisibleCollapsed 是现算收敛（collapsedGroupsSQL）形态的 SearchVisible。
//
// 这是 §14 之前唯一的实现，现在保留为：YSMCLOSET_GROUP_HEAD=0 的退化路径、回退集过大时的
// 退路，以及对照用例里的参考实现（"正确性不变量：结果必须与逐版本可见集 + 收敛逐字段相等"）。
func (r *modelRepo) searchVisibleCollapsed(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	if !spec.Ungrouped {
		grouped, err := r.hasGroupedModels(ctx)
		if err != nil {
			return nil, err
		}
		if !grouped {
			// 恒等收敛 ⇒ 直接走逐版本路径：结果逐字段相同（含 versionCount=1）。
			ungrouped := spec
			ungrouped.Ungrouped = true
			spec = ungrouped
		}
	}
	limit := normalizeLimit(spec.Limit)
	set, args := visibleSetSQL(vis, spec, nil, visibleSetOpts{summary: true})

	// 列表与总数**合并成一次扫描**（只在按组收敛的路径上）：收敛派生表本来就带 GROUP BY、
	// 必须整份物化，窗口函数在它上面算 COUNT(*) 是顺手的事——省掉第二次全量扫描。
	// 逐版本路径（空组库 / grouped=false）不合并：那条路径靠 `ORDER BY updated_at LIMIT`
	// 提前停止，套上窗口就会整表物化（深翻页实测见报告）。
	//
	// SkipTotal 时同样不合并：窗口列本身就是一次计数（COUNT(*) OVER () 要物化整份
	// 派生表），缓存命中路径（设计稿 §10）要求连这条计数都不付。
	merged := !spec.Ungrouped && !spec.SkipTotal
	prefix := "v"
	var query string
	if merged {
		prefix = "w"
		query = `SELECT w.* FROM (SELECT v.*, COUNT(*) OVER () AS total FROM ` + set + ` v) w`
	} else {
		query = `SELECT v.* FROM ` + set + ` v`
	}
	itemArgs := append([]any{}, args...)
	if spec.After != nil {
		query += ` WHERE (` + prefix + `.updated_at < ? OR (` + prefix + `.updated_at = ? AND ` + prefix + `.id > ?))`
		itemArgs = append(itemArgs, spec.After.UpdatedAtMicro, spec.After.UpdatedAtMicro, string(spec.After.ModelID))
	}
	query += ` ORDER BY ` + prefix + `.updated_at DESC, ` + prefix + `.id ASC LIMIT ?`
	itemArgs = append(itemArgs, limit+1)

	rows, err := r.q.QueryContext(ctx, query, itemArgs...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: search models: %w", err)
	}

	collected := make([]searchedRow, 0, limit+1)
	// total 由窗口列带出（合并路径）；没有行时（游标已越过末页 / 空结果）再补一条
	// countVisible——那是唯一还需要单独数一次的场景。
	var (
		total    int
		hasTotal bool
	)
	for rows.Next() {
		var (
			capabilities string
			versions     int
			rowTotal     int
		)
		var (
			scanned *modelRow
			err     error
		)
		if merged {
			scanned, err = scanModelRow(rows, &capabilities, &versions, &rowTotal)
		} else {
			scanned, err = scanModelRow(rows, &capabilities, &versions)
		}
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("mariadb: scan search row: %w", err)
		}
		if merged && !hasTotal {
			total, hasTotal = rowTotal, true
		}
		collected = append(collected, searchedRow{row: scanned, capabilities: capabilities, versions: versions})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("mariadb: iterate search rows: %w", err)
	}
	rows.Close()

	items, err := r.buildSummaries(ctx, collected)
	if err != nil {
		return nil, err
	}

	// SkipFacets 是缓存命中路径（设计稿 §10.5）：分面由缓存层回填，所以这里
	// **一条分面聚合都不发**——不是"发了不用"，而是根本不发（SQL 形状断言钉住）。
	var facets domain.Facets
	if !spec.SkipFacets {
		facets, err = r.facets(ctx, vis, spec)
		if err != nil {
			return nil, err
		}
	}

	if !hasTotal && !spec.SkipTotal {
		// 合并路径没有行（空结果或游标已越过末页）：窗口列带不出 total，补一次计数。
		total, err = r.countVisible(ctx, vis, spec)
		if err != nil {
			return nil, err
		}
	}

	return &domain.SearchResult{
		Items:         items,
		Facets:        facets,
		TotalEstimate: total,
		PolicyEpoch:   vis.PolicyEpoch,
	}, nil
}

// searchedRow 是"扫出来的一行 + 紧随其后的附加列"，列表与按 id 回表共用。
//
// versions 是列表派生表里的 version_count 列（逐版本路径恒为 1）。按 id 回表
// （ByIDs）不知道该口径，留 0，由调用方用代表 id 快照里的 counts 覆盖。
type searchedRow struct {
	row          *modelRow
	capabilities string
	versions     int
}

// buildSummaries 把扫描结果装配成列表条目。
//
// 为什么必须只有这一处：代表 id 快照的命中路径用 ByIDs 取回同样的行，再用同一段
// 装配产出 Items（设计稿 §11.2）。若各自拼一份，字段迟早会漂——最典型的是
// PreviewUnavailableReason（它同时看"有没有已发布版本"和"能力是否可用"），
// 漂了就是"同一行在翻页前后 JSON 不一样"。
func (r *modelRepo) buildSummaries(ctx context.Context, rows []searchedRow) ([]domain.ModelSummary, error) {
	ids := make([]domain.ModelID, len(rows))
	for i, c := range rows {
		ids[i] = c.row.model.ID
	}
	tags, err := r.tagsForModels(ctx, ids)
	if err != nil {
		return nil, err
	}

	items := make([]domain.ModelSummary, 0, len(rows))
	for _, c := range rows {
		summary := c.row.summary(tags[c.row.model.ID])
		summary.Capability = decodeCapability(c.capabilities)
		summary.VersionCount = c.versions
		if c.row.model.PublishedRevisionID == "" || summary.Capability.Static == domain.CapabilityUnavailable {
			summary.PreviewUnavailableReason = previewUnavailableReason
		}
		items = append(items, summary)
	}
	return items, nil
}

// representativeUpdatedAtOffset 是 representativeKey 里 updated_at 段的起始位置（1 基）。
//
// 打包键 = 补(version_sort)‖补(updated_at)‖id，三段分别是 19/19/剩余，所以
// updated_at 段就是 [20, 38]，id 段从 39 起（见 representativeIDOffset）。
const representativeUpdatedAtOffset = representativeIDOffset - 19

// representativeIDsSQL 构造「整份有序代表 id 列表」的查询（代表 id 快照的构建，设计稿 §11.2）。
//
// 与 visibleSetSQL 的 summary 形态**同源不同层**：都用同一份 collapsedGroupsSQL 聚合，
// 但这里不回表（不 JOIN models/sources/model_groups/model_revisions）、不套窗口、
// 不带游标条件——快照要的只是"每组一行 + 计数 + 排序键"，整行是命中路径按 51 个 id
// 才做的事（§11.2 第 3 步）。
//
// 排序键从打包键里**解出来**而不是再回表取：代表版本是谁（id）与它排第几（updated_at）
// 出自同一个 MIN() 聚合。补码还原用 `MAX - 补码`，与 representativeKey 的编码互为逆运算；
// 若改成"JOIN models 取 updated_at"，25k 组就要多 25k 次回表——正是 §11 要消掉的那部分成本。
//
// 方言：SQLite 写 CAST(... AS INTEGER)，MariaDB 写 CAST(... AS SIGNED)；两者对 19 位
// 零填充十进制串给出同一个整数。
func representativeIDsSQL(vis domain.VisibilityFilter, spec domain.SearchSpec) (string, []any) {
	where, args := searchWhere(vis, spec, nil)
	if spec.Ungrouped {
		// 逐版本：一行一个版本，version_count 固定 1（与 visibleSetSQL 的逐版本形态同义）。
		return `SELECT m.id AS id, 1 AS version_count, m.updated_at AS updated_at` + visibleFrom + `
		         WHERE ` + where + `
		         ORDER BY m.updated_at DESC, m.id ASC`, args
	}

	var b strings.Builder
	b.WriteString(`SELECT SUBSTR(g.k, ` + strconv.Itoa(representativeIDOffset) + `) AS id,
		       g.version_count AS version_count,
		       9223372036854775807 - CAST(SUBSTR(g.k, ` + strconv.Itoa(representativeUpdatedAtOffset) + `, 19) AS SIGNED) AS updated_at
		  FROM (SELECT v.gk AS gk, COUNT(*) AS version_count, MIN(` + representativeKey + `) AS k
		          FROM (SELECT m.id AS id, ` + groupKeyExpr + ` AS gk,
		                       m.version_sort AS version_sort, m.updated_at AS updated_at` + visibleFrom + `
		                 WHERE ` + where + `) v
		         GROUP BY v.gk) g
		 ORDER BY updated_at DESC, id ASC`)
	return b.String(), args
}

// ListRepresentativeIDs 返回可见集内**整份**有序代表 id 列表（设计稿 §11.2）。
//
// 语义与 SearchVisible 的 Items 逐条同序（适配器层有同数据集对照用例）：
//   - 收敛模式：每组一行，代表版本与列表同一条规则（version_sort 最大 → updated_at 最新
//     → id 最小），versionCount 是**可见**版本数；
//   - spec.Ungrouped：逐版本，一行一个版本，versionCount 恒 1。
//
// 这是**快照构建**，所以不带游标、不带窗口、不带分页 LIMIT：整份列表只在每个键的 TTL/
// 代次边界上算一次，命中路径按游标下标切片（见 app/searchcache.go）。仍然复刻
// SearchVisible 的同一条"库里没有组就跳过收敛"探测：那时收敛是恒等映射，白付一次 GROUP BY。
func (r *modelRepo) ListRepresentativeIDs(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, limit int) ([]domain.ModelID, []int32, []int64, error) {
	// 物化组头（§14.2）：默认路径。这里**不需要**"库里有没有组"的探测——未分组行
	// 在物化列里就是 head=1/count=1，与现算收敛的 `model:<id>` 分组键结果一致。
	// 回退集过大时 ok=false，退回下面的现算实现（结果相同，代价同改动前）。
	if !spec.Ungrouped && !r.noGroupHead {
		heads, _, ok, err := r.resolveGroupHeads(ctx, vis, spec, nil, limit, false)
		if err != nil {
			return nil, nil, nil, err
		}
		if ok {
			// 空结果返回 **nil** 而不是空切片：现算路径那边是 `var ids []domain.ModelID`，
			// 端口的两条路径必须给出同一种"空"（reflect.DeepEqual 与 JSON 都区分 nil/[]）。
			if len(heads) == 0 {
				return nil, nil, nil, nil
			}
			ids := make([]domain.ModelID, len(heads))
			counts := make([]int32, len(heads))
			micros := make([]int64, len(heads))
			for i, h := range heads {
				ids[i], counts[i], micros[i] = h.id, h.count, h.updated
			}
			return ids, counts, micros, nil
		}
	}
	if !spec.Ungrouped {
		grouped, err := r.hasGroupedModels(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		if !grouped {
			// 恒等收敛 ⇒ 直接走逐版本形状：结果逐字段相同（含 version_count=1）。
			ungrouped := spec
			ungrouped.Ungrouped = true
			spec = ungrouped
		}
	}

	query, args := representativeIDsSQL(vis, spec)
	if limit > 0 {
		// limit 是调用方按内存预算给的硬上限，不是分页：截断了就**不能**当快照用，
		// 由调用方据"返回条数 >= limit"判定（见 ports.go 的契约）。
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("mariadb: list representative ids: %w", err)
	}
	defer rows.Close()

	var (
		ids    []domain.ModelID
		counts []int32
		micros []int64
	)
	for rows.Next() {
		var (
			id      domain.ModelID
			count   int
			updated int64
		)
		if err := rows.Scan(&id, &count, &updated); err != nil {
			return nil, nil, nil, fmt.Errorf("mariadb: scan representative id: %w", err)
		}
		ids = append(ids, id)
		counts = append(counts, int32(count))
		micros = append(micros, updated)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("mariadb: iterate representative ids: %w", err)
	}
	return ids, counts, micros, nil
}

// FacetsVisible 只算五个分面（不取列表、不数总数），供代表 id 快照的**未命中路径**使用。
//
// 为什么要这条端口：未命中时领头者先建快照（ListRepresentativeIDs），列表与总数都由快照给出，
// 唯一还要持久层算的就是分面。继续走 SearchVisible 会把"收敛 + 排序 + 回表"再付一遍——
// round18 在 50k 上实测那正是 192 ms 的重复成本（miss 647 → 838 ms 的主因）。
//
// 口径与 SearchVisible 里的分面**完全同源**：同一条"库里没有组就跳过收敛"探测，
// 再调同一个 facets()。适配器层有"单独算 == 整查副产品"的逐字段对照用例。
func (r *modelRepo) FacetsVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (domain.Facets, error) {
	if !spec.Ungrouped {
		grouped, err := r.hasGroupedModels(ctx)
		if err != nil {
			return domain.Facets{}, err
		}
		if !grouped {
			// 恒等收敛 ⇒ 与 SearchVisible 一样退到逐版本口径，否则"分面按组、列表按版本"。
			ungrouped := spec
			ungrouped.Ungrouped = true
			spec = ungrouped
		}
	}
	return r.facets(ctx, vis, spec)
}

// ByIDs 按 id 批量取回**当前可见**的整行摘要（设计稿 §11.2 第 3 步）。
//
// 可见性谓词与列表逐字相同（visibleClause）：快照里的 id 可能已经不可见、可能已被删，
// 这里一律让它们"取不回"——app 层据此判定快照失效并回源（§11.2 第 4 步）。
// 因此快照偏旧也不会多给一条模型（纵深防御，不依赖代次一定被 bump）。
//
// 不带 ORDER BY：顺序由调用方按快照顺序重排（SQL 侧排序只会白付一次 filesort）。
func (r *modelRepo) ByIDs(ctx context.Context, vis domain.VisibilityFilter, ids []domain.ModelID) ([]domain.ModelSummary, error) {
	rows, err := r.scannedRowsByIDs(ctx, vis, ids)
	if err != nil {
		return nil, err
	}
	return r.buildSummaries(ctx, rows)
}

// scannedRowsByIDs 按 id 批量取整行（保持**传入顺序**；取不回的 id 直接缺席）。
//
// 抽出来是因为有两个调用方要同一份扫描：ByIDs（快照命中路径）与
// searchVisibleMaterialized（物化组头的一页）。后者必须保留"缺行"这个信号
// （len(rows) != len(ids) ⇒ 判本次不适合物化路径），所以这里不做摘要装配。
func (r *modelRepo) scannedRowsByIDs(ctx context.Context, vis domain.VisibilityFilter, ids []domain.ModelID) ([]searchedRow, error) {
	// 空入参不发查询：游标越过末页时命中路径就是从这里返回空页。
	if len(ids) == 0 {
		return nil, nil
	}
	clause, clauseArgs := visibleClause(vis)
	qargs := make([]any, 0, len(clauseArgs)+len(ids))
	qargs = append(qargs, clauseArgs...)
	qargs = append(qargs, idArgs(ids)...)

	rows, err := r.q.QueryContext(ctx,
		`SELECT `+modelRowColumns+`, COALESCE(pr.capabilities, '{}') AS capabilities`+
			visibleFrom+modelGroupsJoin+`
			 LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id
			 WHERE `+clause+` AND m.id IN (`+placeholders(len(ids))+`)`, qargs...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: models by ids: %w", err)
	}
	defer rows.Close()

	collected := make([]searchedRow, 0, len(ids))
	byID := make(map[domain.ModelID]searchedRow, len(ids))
	for rows.Next() {
		var capabilities string
		scanned, err := scanModelRow(rows, &capabilities)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan model by id: %w", err)
		}
		// versions 留 0：组口径的版本数在这里算不出来（见 searchedRow 注释）。
		collected = append(collected, searchedRow{row: scanned, capabilities: capabilities})
		byID[scanned.model.ID] = searchedRow{row: scanned, capabilities: capabilities}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate models by ids: %w", err)
	}
	// 按传入顺序重排（IN 查询的行序由优化器决定，不能当契约用）。
	out := make([]searchedRow, 0, len(collected))
	for _, id := range ids {
		if row, ok := byID[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// countVisible 返回忽略游标的可见命中总数（分页总数估计）。
//
// 与列表共用同一份收敛后的可见集，因此总数是"组数"而不是"版本数"（ADR 0003 §3）。
func (r *modelRepo) countVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (int, error) {
	set, args := visibleSetSQL(vis, spec, nil, visibleSetOpts{})
	var n int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+set+` v`, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("mariadb: count visible models: %w", err)
	}
	return n, nil
}

// facets 计算五个分面；每个分面忽略自身筛选。
//
// 性能（2026-11-20 基线实测，50,000 模型 / 250,000 关联）：
// 旧实现每个分面各发一条查询、每条都把可见集重扫一遍，五条合计约 1,300 ms，
// 是「关键词＋分面 p95 ≤ 300 ms」不达标的主因。现在按「生效的跳过集合」分组：
//
//   - 没有被筛选的分面（skip=nil）共享同一份 WHERE，可以**一次聚合**得到；
//   - 有筛选的分面各自忽略自己，因此各自一条（skip=自身）。
//
// 于是查询条数从固定 5 条降到 1 条（无分面筛选）~ k+1 条（k 个类型有筛选），
// 且同一份可见集在每个分组里只扫一遍。实测 facet_only 从 1,370 ms 降到约 250 ms。
func (r *modelRepo) facets(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (domain.Facets, error) {
	// 五个切片**预先置成空切片**而不是 nil：分面现在除了本函数的 SQL 聚合，还有应用层
	// 的单遍聚合（设计稿 §13，app.FacetsFromTags）。两条路径必须逐字段相等，而 nil 与
	// `[]` 在 reflect.DeepEqual 下不等、在 JSON 里一个是 null 一个是 []——同一次检索
	// 换个路径就换一种空值形状，客户端得同时防两种。SQLite 侧本来就走空切片
	// （tagCounts 初始化 out := []domain.FacetCount{}），这里对齐它，两个后端也一致。
	out := domain.Facets{
		Author:    []domain.FacetCount{},
		Work:      []domain.FacetCount{},
		Character: []domain.FacetCount{},
		Rating:    []domain.FacetCount{},
		Custom:    []domain.FacetCount{},
	}
	// 物化路（热路径优化）：没有筛选时五个类型共用同一份可见集，直接用**代表版本集合**
	// 单遍聚合，省掉"再算一次收敛"。
	//
	// 为什么必须换掉：分面原先走 visibleSetSQL（collapsedGroupsSQL），而它每次都把整份
	// 可见集重新 GROUP BY 一遍。50k×2 实测：分面 508 ms，其中 ~220 ms 是这次重复收敛；
	// 而代表版本集合在物化路径上本来就算过一次（同一个事务、同一份快照）。有筛选时
	// 仍走原 SQL——那条有"排除自身类型的筛选"语义，且实测只要 13–60 ms，不值得冒险。
	//
	// 适用条件刻意收窄到"**无关键词、无筛选**"：关键词查询下可见集被词元条件剪得很小，
	// 原 SQL 只要 10–30 ms，而代表集合单遍要先把整份代表列表取出来（50k 实测 108 ms）——
	// 那会把 kw_* 用例从 62 ms 拖到 82 ms（实测），属于"优化了错的形态"。
	groups := facetGroups(spec.Filters)
	keywordFree := len(spec.PrefixTerms) == 0 && len(spec.CJKLiterals) == 0
	if keywordFree && len(groups) == 1 && groups[0].skip == nil && !r.noGroupHead {
		if f, ok, err := r.facetsFromRepresentatives(ctx, vis, spec, groups[0].types); err != nil {
			return domain.Facets{}, err
		} else if ok {
			return f, nil
		}
	}
	for _, group := range facetGroups(spec.Filters) {
		counts, err := r.facetGroupCounts(ctx, vis, spec, group)
		if err != nil {
			return domain.Facets{}, err
		}
		for _, c := range counts {
			switch c.Type {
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
	}
	return out, nil
}

// facetsFromRepresentatives 用代表版本集合（ListRepresentativeIDs 的全量形态）单遍
// 聚合分面，替代"再算一次收敛"。ok=false 表示这条请求不适合该路径（调用方退回原 SQL）。
//
// 正确性依据：分面的口径是"每个可见**组**计一次"，而代表版本集合就是"每组一个可见代表"
// ——与 collapsedGroupsSQL 的 rep_id 集合按定义相同（两者的一致性由
// TestMaterializedHeadMatchesCollapsed 与 sqlite/mariadb 的 parity 用例兜住）。
// 这里只是把"谁的代表"从 SQL 收敛换成同一次事务里已经解析好的代表集合。
func (r *modelRepo) facetsFromRepresentatives(ctx context.Context, vis domain.VisibilityFilter,
	spec domain.SearchSpec, types []domain.TagType) (domain.Facets, bool, error) {
	ids, _, _, err := r.ListRepresentativeIDs(ctx, vis, spec, 0)
	if err != nil {
		return domain.Facets{}, false, err
	}
	if len(ids) == 0 {
		return domain.Facets{
			Author: []domain.FacetCount{}, Work: []domain.FacetCount{}, Character: []domain.FacetCount{},
			Rating: []domain.FacetCount{}, Custom: []domain.FacetCount{},
		}, true, nil
	}
	counts, err := r.FacetCountsForModels(ctx, ids)
	if err != nil {
		return domain.Facets{}, false, err
	}
	// 只保留本组负责的类型：分面按类型分组时，其他类型由它们自己的那一次查询负责
	// （五个类型在全类型分组里只出现一次，这里过滤是幂等的，但保留判断能让"只算某些
	// 类型"的调用形态也正确）。
	if len(types) > 0 && len(types) < len(domain.FacetTypes) {
		allowed := make(map[domain.TagType]struct{}, len(types))
		for _, t := range types {
			allowed[t] = struct{}{}
		}
		filtered := counts[:0]
		for _, c := range counts {
			if _, ok := allowed[c.Type]; ok {
				filtered = append(filtered, c)
			}
		}
		counts = filtered
	}
	return app.MergeFacetCounts([][]domain.FacetCount{counts}), true, nil
}

// facetGroup 是一组共用同一份 WHERE 的分面类型。
type facetGroup struct {
	types []domain.TagType
	// skip 为 nil 表示这些分面都没有被筛选；否则这些分面「只忽略 skip 这一个类型」。
	skip *domain.TagType
}

// facetGroups 把五个分面按生效的 skip 分组。顺序稳定（先未筛选组，再按 FacetTypes 序）。
func facetGroups(f domain.Filters) []facetGroup {
	unfiltered := make([]domain.TagType, 0, len(domain.FacetTypes))
	var filtered []facetGroup
	for _, typ := range domain.FacetTypes {
		if len(f.ForType(typ)) == 0 {
			unfiltered = append(unfiltered, typ)
			continue
		}
		t := typ
		filtered = append(filtered, facetGroup{types: []domain.TagType{typ}, skip: &t})
	}
	out := make([]facetGroup, 0, len(filtered)+1)
	if len(unfiltered) > 0 {
		out = append(out, facetGroup{types: unfiltered, skip: nil})
	}
	return append(out, filtered...)
}

// facetGroupCounts 用一个分组计算若干分面的计数。
//
// SQL 形状（三处都是为了把「每个关联一行」变成「每个标签一行」）：
//  1. 可见集写成**派生表 v 并 JOIN**，而不是 `mt.model_id IN (子查询)`。
//     这是整条查询快慢的分水岭：IN 子查询会被逐行重算（实测 'mik' 前缀的分面
//     查询扫描 5,369,234 行 / 985 ms），派生表只物化一次（13 ms）。
//  2. 最内层只 GROUP BY mt.tag_id，不 JOIN tags —— 避免为每个关联行回查一次 tags；
//     聚合结果（几百行）再 JOIN tags 补 type/name。
//  3. 用 ROW_NUMBER() 按类型排名并截断到 domain.FacetLimit，保持「每类型最多 200 条、
//     按 COUNT 降序、同数按 name 升序」的原语义。
//
// 计数用 COUNT(*) 而不是 COUNT(DISTINCT mt.model_id)：model_tags 的主键是
// (model_id, tag_id)，同一 tag_id 下 model_id 天然唯一，两者等价而前者省掉去重开销。
func (r *modelRepo) facetGroupCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, group facetGroup) ([]domain.FacetCount, error) {
	// 可见集与列表同源（含默认的按组收敛）：分面因此按"组"计数，而不是按版本，
	// 否则列表 1 条、分面却数出 3 个（ADR 0003 §3）。
	set, args := visibleSetSQL(vis, spec, group.skip, visibleSetOpts{materialize: true})

	// 占位符顺序 = 派生表里的可见集条件 → 类型限定 → 每类型条数上限。
	qargs := make([]any, 0, len(args)+len(group.types)+1)
	qargs = append(qargs, args...)

	var b strings.Builder
	b.WriteString(`SELECT y.type, y.id, y.name, y.c FROM (
		SELECT t.type AS type, t.id AS id, t.name AS name, g.c AS c,
		       ROW_NUMBER() OVER (PARTITION BY t.type ORDER BY g.c DESC, t.name ASC) AS rn
		  FROM (SELECT mt.tag_id AS tid, COUNT(*) AS c
		          FROM model_tags mt
		          JOIN ` + set + ` v
		            ON v.id = mt.model_id`)
	// 只对「部分类型」分组时才需要限定类型；全类型时省掉这次 semi-join。
	if len(group.types) < len(domain.FacetTypes) {
		b.WriteString(`
		         WHERE mt.tag_id IN (SELECT tt.id FROM tags tt WHERE tt.type IN (` +
			placeholders(len(group.types)) + `))`)
		for _, typ := range group.types {
			qargs = append(qargs, string(typ))
		}
	}
	b.WriteString(`
		         GROUP BY mt.tag_id) g
		  JOIN tags t ON t.id = g.tid
	) y WHERE y.rn <= ? ORDER BY y.type ASC, y.rn ASC`)
	qargs = append(qargs, normalizeLimit(domain.FacetLimit))

	rows, err := r.q.QueryContext(ctx, b.String(), qargs...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: facet counts: %w", err)
	}
	defer rows.Close()
	out := []domain.FacetCount{}
	for rows.Next() {
		var (
			c domain.FacetCount
			n int
		)
		if err := rows.Scan(&c.Type, &c.TagID, &c.Name, &n); err != nil {
			return nil, fmt.Errorf("mariadb: scan facet count: %w", err)
		}
		c.Count = n
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate facet counts: %w", err)
	}
	return out, nil
}

// SuggestVisible 返回可见集合内的标签联想。
//
// 计数口径与检索同源：库里有组（也就是默认检索会收敛）时按**组**计数，否则按版本。
// 模式由适配器自己探测（与 SearchVisible 完全同一个探测、同一份可见集），原因见
// suggestVisible；端口签名里没有 SearchSpec，因此联想没有独立的 grouped 开关——
// 它跟随"默认检索"的口径，这正是"联想数字与分面徽标必须相等"所要求的。
func (r *modelRepo) SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	grouped, err := r.hasGroupedModels(ctx)
	if err != nil {
		return nil, err
	}
	return r.suggestVisible(ctx, vis, prefix, types, limit, grouped)
}

// suggestVisible 是 SuggestVisible 的实现，grouped 决定**计数口径**（候选集不跟着变）。
//
// 口径（round 12 的裁决，取代 T3 的"保留现状并写进文档"）：
//   - grouped：可见集 = visibleSetSQL 的 id-only 形态，即"每组一行（rep_id）"，
//     与 facets / countVisible 是同一份派生表 ⇒ 同一个标签在联想里的数字与分面
//     徽标必然相等（按组计数）；
//   - !grouped（?grouped=false 或库里还没有任何组）：同一份 visibleSetSQL 的逐版本
//     形态，一行一个版本 ⇒ 计数回到按版本。
//
// 候选集语义不变：仍然是"canonical 前缀命中 + 至少一个可见命中 + 类型过滤"，排序
// 与截断也不变（计数降序、name 升序、LIMIT）。随口径变化的只有"可见命中"指哪批行：
// 收敛模式下是代表版本，于是**只挂在非代表版本上的标签不再出现**——这与分面一致
// （分面本来就不列它：分面只数代表版本）。这正是"同口径"的必然结果，而不是副作用；
// 反过来若为了保住这类标签而保留它们，数字又会变回按版本（1 vs 0），病灶原样留下。
//
// 形状与 facets 同源（同一份 visibleSetSQL），但用 `IN (子查询)` 而不是 `JOIN 派生表`：
// 派生表（收敛后的 rep_id 集合）没有索引，JOIN 进来会被优化器当成"无键派生表 + BNL join"
// 在 mt 的每一行上重扫——实测 5,000 模型 / 100 组 / 200 标签：JOIN 形状 59 ms，
// IN 子查询形状 10.7 ms（结果逐字节相同）。IN 让可见集只物化（MATERIALIZED）一次再逐行
// 探测，tags → model_tags 的前缀顺序则由 STRAIGHT_JOIN 固定（EXPLAIN 中 mt 是
// `type=ref key=idx_model_tags_tag ref=t.id`），联想仍由前缀驱动，没有退化成全表收敛。
// 为什么必须固定顺序：tags 上的前缀过滤通常只剩 1~2 个标签，先按 tag_id 取到这些标签的
// 关联行（远小于全表），再逐行探测可见集；反过来让优化器自由选择时，它会从 model_tags
// 全表出发、对每行探测可见集，实测 340 ms → 10 ms。
func (r *modelRepo) suggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped bool) ([]domain.TagSuggestion, error) {
	// 物化路（热路径优化）：联想原本每次都要把整份可见集收敛一遍，代价 O(可见集)——
	// 50k×2 实测 596 ms，而它是在**每次按键**上跑的（没有响应缓存）。换成"可见头 +
	// 被挡掉的头所在组的可见代表"之后，扫描量只跟**前缀命中的那个标签的关联行**成正比
	// （实测 1.5k 行），前缀越短也只是多几行，与库规模基本无关。
	if grouped && !r.noGroupHead {
		out, ok, err := r.suggestVisibleRepresentatives(ctx, vis, prefix, types, limit)
		if err != nil {
			return nil, err
		}
		if ok {
			return out, nil
		}
	}
	return r.suggestVisibleCollapsed(ctx, vis, prefix, types, limit, grouped)
}

// suggestVisibleRepresentatives 是联想的物化实现：可见头 + 被挡掉的头的替换代表。
//
// 与 collapsed 形态的等价性：联想的数字口径是"每个可见**组**计一次"，而
// "可见头 ∪ 被挡头的组代表"就是那批组（头的可见性不成立时，组代表由
// correctedGroupHeads 按同一条排序规则选出）。两者集合相同 ⇒ 计数相同。
//
// ok=false 表示不适合这条路径（回退集过大），调用方退回现算形态。
func (r *modelRepo) suggestVisibleRepresentatives(ctx context.Context, vis domain.VisibilityFilter,
	prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, bool, error) {
	spec := domain.SearchSpec{} // 联想没有关键词/分面筛选；前缀是 tags.canonical 上的条件
	headCounts, err := r.suggestCounts(ctx, vis, spec, prefix, types, suggestHeadsOnly, nil)
	if err != nil {
		return nil, false, err
	}

	corrections, exceeded, err := r.groupHeadCorrections(ctx, vis, spec)
	if err != nil {
		return nil, false, err
	}
	if exceeded {
		return nil, false, nil
	}
	// 只补正"前缀命中的标签挂在其中的组"。
	//
	// 为什么可以这样收窄：一个组只有在其**代表**身上挂着某个前缀标签时才影响该标签的
	// 数字，而代表一定也是该标签的持有者 ⇒ 这样的组必然出现在"持有前缀标签的组"里。
	// 反过来，其余组无论代表是谁都贡献 0。收窄之后补正的工作量只跟前缀命中行数相关，
	// 与"库里有多少组需要补正"无关 —— 50k 实测 735 组 → 命中组后 34 ms → 2 ms 量级。
	if len(corrections) > 0 {
		hit, err := r.groupsCarryingPrefix(ctx, prefix, types)
		if err != nil {
			return nil, false, err
		}
		corrections = intersectKeys(corrections, hit)
	}
	if len(corrections) == 0 {
		return mergeSuggestions(headCounts, nil, limit), true, nil
	}

	where, args := searchWhere(vis, spec, nil)
	reps, err := r.correctedGroupHeads(ctx, where, args, corrections)
	if err != nil {
		return nil, false, err
	}
	ids := make([]domain.ModelID, 0, len(reps))
	for _, rep := range reps {
		ids = append(ids, rep.id)
	}
	fixCounts, err := r.suggestCounts(ctx, vis, spec, prefix, types, suggestByIDs, ids)
	if err != nil {
		return nil, false, err
	}
	return mergeSuggestions(headCounts, fixCounts, limit), true, nil
}

// groupsCarryingPrefix 返回"持有前缀命中标签"的组键集合（真实组 id 或 `model:<id>`）。
//
// 不做可见性判定：这里只用来**收窄**补正范围，多返回一些只会多查几行，不会算错。
func (r *modelRepo) groupsCarryingPrefix(ctx context.Context, prefix string, types []domain.TagType) (map[string]struct{}, error) {
	// 形状说明：**不要**在这里写 `SELECT DISTINCT COALESCE(group_id, CONCAT(...))`。
	// 那会让优化器对全部命中行做一次"计算列排序去重"，50k 实测一条 484 ms——
	// 比它要服务的联想本体还贵。改成投影两列、由 Go 侧用 map 去重：
	// 组键的构造规则（空 group_id ⇒ `model:<id>`）本来就是 Go 里的约定（standaloneGroupPrefix）。
	query := `SELECT STRAIGHT_JOIN m.group_id, m.id
	          FROM tags t
	          JOIN model_tags mt ON mt.tag_id = t.id
	          JOIN models m ON m.id = mt.model_id
	          WHERE t.canonical LIKE ? ESCAPE '\\'`
	args := []any{escapeLike(textnorm.Normalize(prefix)) + "%"}
	if len(types) > 0 {
		query += ` AND t.type IN (` + placeholders(len(types)) + `)`
		for _, typ := range types {
			args = append(args, string(typ))
		}
	}
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: groups carrying prefix: %w", err)
	}
	defer rows.Close()
	out := make(map[string]struct{}, 64)
	for rows.Next() {
		var (
			gid *string
			id  string
		)
		if err := rows.Scan(&gid, &id); err != nil {
			return nil, fmt.Errorf("mariadb: scan group key: %w", err)
		}
		if gid != nil && *gid != "" {
			out[*gid] = struct{}{}
			continue
		}
		out[standaloneGroupPrefix+id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate group keys: %w", err)
	}
	return out, nil
}

// intersectKeys 保留 want 里出现过的键（保持 corrections 的相对顺序无关紧要：
// correctedGroupHeads 按组查，顺序不影响结果）。
func intersectKeys(corrections []string, want map[string]struct{}) []string {
	out := make([]string, 0, len(corrections))
	for _, k := range corrections {
		if _, ok := want[k]; ok {
			out = append(out, k)
		}
	}
	return out
}

// suggestCountMode 选 suggestCounts 的取数形态。
type suggestCountMode int

const (
	// suggestHeadsOnly 只数可见头（主查询）。
	suggestHeadsOnly suggestCountMode = iota
	// suggestByIDs 数给定 id（补正代表），**不再**重复可见性判定：这些 id 已经由
	// correctedGroupHeads 在同一个 where 下选出，重复判一次只会多付代价。
	suggestByIDs
)

// suggestCounts 数"前缀命中的标签在这批模型里出现多少次"。
func (r *modelRepo) suggestCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec,
	prefix string, types []domain.TagType, mode suggestCountMode, ids []domain.ModelID) ([]domain.TagSuggestion, error) {
	if mode == suggestByIDs {
		if len(ids) == 0 {
			return nil, nil
		}
		acc := make(map[domain.TagID]domain.TagSuggestion, 16)
		for start := 0; start < len(ids); start += facetChunk {
			end := start + facetChunk
			if end > len(ids) {
				end = len(ids)
			}
			part, err := r.suggestCountsChunk(ctx, vis, spec, prefix, types, suggestByIDs, ids[start:end])
			if err != nil {
				return nil, err
			}
			for _, s := range part {
				if prev, ok := acc[s.TagID]; ok {
					prev.Count += s.Count
					acc[s.TagID] = prev
					continue
				}
				acc[s.TagID] = s
			}
		}
		out := make([]domain.TagSuggestion, 0, len(acc))
		for _, s := range acc {
			out = append(out, s)
		}
		return out, nil
	}
	return r.suggestCountsChunk(ctx, vis, spec, prefix, types, mode, nil)
}

// suggestCountsChunk 是单条 SQL：tags 前缀 → model_tags → models。
//
// 形状与 collapsed 形态同源（STRAIGHT_JOIN 固定 tags 先驱动，见 suggestVisible 的注释），
// 只是把"可见集派生表"换成"可见头"或"给定 id 列表"。
func (r *modelRepo) suggestCountsChunk(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec,
	prefix string, types []domain.TagType, mode suggestCountMode, ids []domain.ModelID) ([]domain.TagSuggestion, error) {
	// 注意不能直接拼 visibleFrom（它以 ` FROM models m JOIN sources …` 开头，会跟上面
	// 已经写好的 `JOIN models m` 重复成两句 FROM）。这里只补 sources 那一跳——
	// 可见性谓词里引用了 `s.`，这一跳不能省。
	query := `SELECT STRAIGHT_JOIN t.id, t.type, t.name, COUNT(*) AS c
	          FROM tags t
	          JOIN model_tags mt ON mt.tag_id = t.id
	          JOIN models m ON m.id = mt.model_id
	          JOIN sources s ON s.id = m.source_id`
	where, whereArgs := searchWhere(vis, spec, nil)
	args := make([]any, 0, 1+len(types)+len(whereArgs)+len(ids))

	query += ` WHERE t.canonical LIKE ? ESCAPE '\\'`
	args = append(args, escapeLike(textnorm.Normalize(prefix))+"%")
	if len(types) > 0 {
		query += ` AND t.type IN (` + placeholders(len(types)) + `)`
		for _, t := range types {
			args = append(args, string(t))
		}
	}
	switch mode {
	case suggestHeadsOnly:
		// searchWhere 里已经含可见性谓词（state/source/受限标签），这里只再加"头"。
		query += ` AND ` + where + ` AND m.is_group_head = 1`
		args = append(args, whereArgs...)
	case suggestByIDs:
		// 只数非头代表（m.is_group_head = 0）：groupHeadCorrections 返回的是"组内有任意
		// 不可见成员"的组（包含"头本身可见、但非头版本不可见"的组），这类组的代表仍是全局头，
		// 已经在 suggestHeadsOnly 里计过一次；这里排除 m.is_group_head = 1 保证两批计数严格互斥。
		query += ` AND m.is_group_head = 0 AND mt.model_id IN (` + placeholders(len(ids)) + `)`
		for _, id := range ids {
			args = append(args, string(id))
		}
	}
	query += ` GROUP BY t.id, t.type, t.name`

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: suggest counts: %w", err)
	}
	defer rows.Close()
	out := make([]domain.TagSuggestion, 0, 8)
	for rows.Next() {
		var (
			s domain.TagSuggestion
			n int
		)
		if err := rows.Scan(&s.TagID, &s.Type, &s.Name, &n); err != nil {
			return nil, fmt.Errorf("mariadb: scan suggestion: %w", err)
		}
		s.Count = n
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate suggestions: %w", err)
	}
	return out, nil
}

// mergeSuggestions 累加两批计数并按 **计数降序、名称升序** 截断。
//
// 排序规则必须与 collapsed 形态的 `ORDER BY c DESC, t.name ASC` 逐字一致：同一个前缀
// 在两条路径上必须给出同一个顺序，否则"命中率高的标签在前"这条产品语义会随实现漂移。
// 计入 id 只为让相等的 (count, name) 有确定顺序（SQL 那边此时顺序未定义，测试不会依赖）。
func mergeSuggestions(head, fix []domain.TagSuggestion, limit int) []domain.TagSuggestion {
	acc := make(map[domain.TagID]domain.TagSuggestion, len(head)+len(fix))
	for _, batch := range [][]domain.TagSuggestion{head, fix} {
		for _, s := range batch {
			if prev, ok := acc[s.TagID]; ok {
				prev.Count += s.Count
				acc[s.TagID] = prev
				continue
			}
			acc[s.TagID] = s
		}
	}
	out := make([]domain.TagSuggestion, 0, len(acc))
	for _, s := range acc {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].TagID < out[j].TagID
	})
	if n := normalizeLimit(limit); len(out) > n {
		out = out[:n]
	}
	return out
}

func (r *modelRepo) suggestVisibleCollapsed(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped bool) ([]domain.TagSuggestion, error) {
	// 复用 visibleSetSQL 而不是自己拼可见性条件：联想与分面/总数必须是同一份派生表，
	// 否则"同一个标签两个数字"的病根会重新长回来。materialize 与 facets 一致。
	// spec 只带 Ungrouped：联想没有关键词/分面筛选，前缀是 tags.canonical 上的条件。
	set, setArgs := visibleSetSQL(vis, domain.SearchSpec{Ungrouped: !grouped}, nil,
		visibleSetOpts{materialize: true})

	query := `SELECT STRAIGHT_JOIN t.id, t.type, t.name, COUNT(*) AS c
	          FROM tags t
	          JOIN model_tags mt ON mt.tag_id = t.id
	          WHERE t.canonical LIKE ? ESCAPE '\\'`
	// 参数顺序必须与 SQL 文本里的占位符顺序一致：前缀 → 类型 → 可见集（子查询在 WHERE 里）。
	args := make([]any, 0, len(setArgs)+1+len(types)+1)
	// 归一唯一实现在 internal/textnorm（canonical 本身就是它的产物）：NFKC + casefold
	// + 空白折叠，全角/大小写/中文前缀与两个后端都对齐。
	args = append(args, escapeLike(textnorm.Normalize(prefix))+"%")
	if len(types) > 0 {
		query += ` AND t.type IN (` + placeholders(len(types)) + `)`
		for _, t := range types {
			args = append(args, string(t))
		}
	}
	query += ` AND mt.model_id IN (SELECT v.id FROM ` + set + ` v)`
	args = append(args, setArgs...)
	// COUNT(*) 与原来的 COUNT(DISTINCT mt.model_id) 等价：结果按 t.id 分组，而
	// (model_id, tag_id) 是 model_tags 的主键，同一标签下 model_id 不会重复。
	query += ` GROUP BY t.id, t.type, t.name ORDER BY c DESC, t.name ASC LIMIT ?`
	args = append(args, normalizeLimit(limit))

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: suggest tags: %w", err)
	}
	defer rows.Close()
	out := []domain.TagSuggestion{}
	for rows.Next() {
		var (
			s domain.TagSuggestion
			n int
		)
		if err := rows.Scan(&s.TagID, &s.Type, &s.Name, &n); err != nil {
			return nil, fmt.Errorf("mariadb: scan suggestion: %w", err)
		}
		s.Count = n
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate suggestions: %w", err)
	}
	return out, nil
}

// searchWhere 组装 WHERE 子句：可见性 AND 关键词 AND 分面（skip 类型的分面不参与）。
func searchWhere(vis domain.VisibilityFilter, spec domain.SearchSpec, skip *domain.TagType) (string, []any) {
	clause, args := visibleClause(vis)
	parts := []string{clause}

	if kw, kwArgs := keywordClause(spec); kw != "" {
		parts = append(parts, kw)
		args = append(args, kwArgs...)
	}
	if fc, fcArgs := facetClause(spec.Filters, skip); fc != "" {
		parts = append(parts, fc)
		args = append(args, fcArgs...)
	}
	return strings.Join(parts, " AND "), args
}

// keywordClause 生成关键词条件：词元前缀 + 字面二元组包含，两组之间 AND。
//
// 与 sqlite 版的对应关系（设计稿 §4.1）：
//   - PrefixTerms：FTS5 `"term"*`（词首前缀） → model_terms 上的 `term LIKE 'term%'`；
//   - CJKLiterals：`search_key LIKE '%term%'`（字面包含） → 逐 2-gram 必须存在（term = ?）。
//
// 写法：每个单元写成**不相关**的 `m.id IN (SELECT model_id FROM model_terms WHERE …)`，
// 而不是 `EXISTS (SELECT 1 FROM model_terms kt WHERE kt.model_id = m.id AND …)`。
// 语义等价（model_terms.model_id 是主键列，非 NULL），代价差一个数量级：
//
//	EXISTS 写法在分面查询里会退化成「每个模型都去扫一遍词元前缀区间」——
//	实测 '狐'（命中 1,667 个模型、词元区间 1,673 行）时，优化器对 49,903 个模型
//	逐个 range 扫描 idx_model_terms_term，单条分面查询即 1,100 ms 以上。
//	IN 写法让优化器把子查询物化/半连接一次，同样的查询降到毫秒级。
//
// 字面单元里出现非词字符（"%"、"mik*"）时返回恒假条件：词元表只含词字符及其 n-gram，
// 无法表达这种字面包含；sqlite 侧对应的 LIKE 也做了通配符转义，同样无命中。
func keywordClause(spec domain.SearchSpec) (string, []any) {
	var parts []string
	var args []any

	for _, term := range spec.PrefixTerms {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		parts = append(parts,
			`m.id IN (SELECT kt.model_id FROM model_terms kt WHERE kt.term LIKE ? ESCAPE '\\')`)
		args = append(args, escapeLike(term)+"%")
	}
	for _, lit := range spec.CJKLiterals {
		reqs, ok := literalTerms(lit)
		if !ok {
			return "0 = 1", nil
		}
		for _, req := range reqs {
			parts = append(parts,
				`m.id IN (SELECT kt.model_id FROM model_terms kt WHERE kt.term = ?)`)
			args = append(args, req)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}

// facetClause 生成分面筛选条件：同一类型内 OR，类型之间 AND。
//
// 同样用不相关 IN（见 keywordClause 的说明）：每个类型的取值集合只物化一次，
// 而不是对每个候选模型重查一遍 model_tags。
func facetClause(f domain.Filters, skip *domain.TagType) (string, []any) {
	var parts []string
	var args []any
	for _, typ := range domain.FacetTypes {
		if skip != nil && *skip == typ {
			continue
		}
		ids := f.ForType(typ)
		if len(ids) == 0 {
			continue
		}
		parts = append(parts,
			`m.id IN (SELECT fct.model_id FROM model_tags fct WHERE fct.tag_id IN (`+placeholders(len(ids))+`))`)
		args = append(args, idArgs(ids)...)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, " AND "), args
}

// tagsForModels 批量读取多个模型的标签，避免 N+1 查询。
func (r *modelRepo) tagsForModels(ctx context.Context, ids []domain.ModelID) (map[domain.ModelID][]domain.Tag, error) {
	out := map[domain.ModelID][]domain.Tag{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT mt.model_id, t.id, t.type, t.name, t.canonical
		 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		 WHERE mt.model_id IN (`+placeholders(len(ids))+`)
		 ORDER BY t.type ASC, t.canonical ASC`, idArgs(ids)...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: tags for models: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			modelID domain.ModelID
			t       domain.Tag
		)
		if err := rows.Scan(&modelID, &t.ID, &t.Type, &t.Name, &t.Canonical); err != nil {
			return nil, fmt.Errorf("mariadb: scan model tag: %w", err)
		}
		out[modelID] = append(out[modelID], t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate model tags: %w", err)
	}
	return out, nil
}

// FacetCountsForModels 聚合**这些模型**的标签计数（设计稿 §13.2 第 2/3 步）。
//
//	SELECT t.type, t.id, t.name, g.c FROM (
//	    SELECT mt.tag_id AS tid, COUNT(*) AS c
//	      FROM model_tags mt
//	     WHERE mt.model_id IN (<这一批>)
//	     GROUP BY mt.tag_id) g
//	  JOIN tags t ON t.id = g.tid
//
// 为什么把聚合下推到库里（Fix round 1）：把标签行搬回 Go 再数，代价是"每行一次 Scan +
// 一个切片 append"——20k/10k 组实测 5 万行 ~64 ms / 28 MB 分配；而这里每批只回几百行
// （按**标签**数，不按关联数），Go 侧只剩跨批相加与排序。省掉的正是"搬运"本身。
//
//   - **先只按 mt.tag_id 分组、再 JOIN tags 补 type/name**（与 facetGroupCounts 的第 2 条
//     同一裁决）：把 `JOIN tags` 放进分组内会让 GROUP BY 的三列都变成字符串（含 t.name），
//     实测迫使 MariaDB 对每批 5 千行做长键 filesort——1000 个 id 的同一查询从 5.6 ms 涨到
//     10.5 ms（20k/10k 组基准库，Fix round 1）。分组后再 JOIN 只处理几百行。
//   - COUNT(*) 与 COUNT(DISTINCT mt.model_id) 等价：(model_id, tag_id) 是主键，
//     同一标签下 model_id 天然唯一，前者省掉去重开销（与 facetGroupCounts 同一裁决）；
//   - **不带 ORDER BY / LIMIT**：截断由调用方在相加之后做。先截断会让计数变少；
//     每批白付一次 filesort 也不值得（实测同样 1000 个 id，带 ORDER BY 151 ms vs 64 ms）；
//   - 不做可见性过滤：id 已来自可见代表集（见 ports.go 的契约）。
//
// 分批与并行（2026-11-30，写后重建的分面段是最大单项）：
//
// 50k×2（25,000 个代表）实测分面段 267 ms，逐批拆开看每批 1000 个 id ≈9.8 ms，
// 也就是**每个 id 一次覆盖索引点查**——25 批之间没有任何依赖，串行跑等于把 4 个核
// 晾着。并行后（同一批 SQL、同样跨批相加）实测 84 ms；batch 大小对总耗时无影响
// （1000 vs 2500 在 4 并发下 84.2 vs 86.4 ms），所以批大小维持 1000（临时表更小）。
//
// 并行批在**连接池的独立连接**上执行，因此不与调用方事务共用同一个 MVCC 快照。
// 这是有意的、且不改变可见性：可见性由**传入的 id 集合**保证（只对这些 id 的标签行
// 计数），快照差异只能让某个计数包含"毫秒之后才挂上的标签"，不可能把 id 集合之外的
// 模型算进来。串行路径（单批、或没有池可用时）仍走调用方的连接。
func (r *modelRepo) FacetCountsForModels(ctx context.Context, ids []domain.ModelID) ([]domain.FacetCount, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) <= facetChunk || r.pool == nil || r.facetSem == nil {
		return facetCountsSerial(ctx, r.q, ids)
	}
	return r.facetCountsParallel(ctx, ids)
}

// facetChunk 是分面分批的批大小：单批一次 IN 列表，批之间互不依赖。
//
// 为什么是 1000：
//   - 绑定参数上限：SQLite 的 SQLITE_MAX_VARIABLE_NUMBER 是 32766，逐版本 50k 库若一条
//     IN 到底会直接 "too many SQL variables"（整次重建退路，比不做还慢）；
//   - 往返 vs 临时表：每批的 IN 列表会被物化成临时表再做 1000 次主键范围探测。批太大
//     （一条 5 万）临时表与语句解析变重，批太小（100）往返与临时表开销占比过高；
//     20k/10k 组基准库实测（Fix round 1 报告）：批 1000 与批 10000 的分面段总耗时差
//     在 1–2 ms 内，而批 1000 的单批临时表只有 1000 行、峰值内存更平滑。
const facetChunk = 1000

// facetCountsSerial 逐批算完再相加（用调用方的连接：与调用方同一快照）。
func facetCountsSerial(ctx context.Context, q querier, ids []domain.ModelID) ([]domain.FacetCount, error) {
	acc := make(map[domain.TagID]domain.FacetCount, 64)
	for start := 0; start < len(ids); start += facetChunk {
		end := start + facetChunk
		if end > len(ids) {
			end = len(ids)
		}
		part, err := facetCountsChunk(ctx, q, ids[start:end])
		if err != nil {
			return nil, err
		}
		mergeFacetCounts(acc, part)
	}
	return sortedFacetCounts(acc), nil
}

// facetCountsParallel 把各批摊到 facetSem 限定的并发里；任一批失败即整体失败
// （半份计数不能当分面用，见 app 层的退路）。
func (r *modelRepo) facetCountsParallel(ctx context.Context, ids []domain.ModelID) ([]domain.FacetCount, error) {
	chunks := (len(ids) + facetChunk - 1) / facetChunk
	parts := make([][]domain.FacetCount, chunks)
	errs := make([]error, chunks)
	// 把信号量取到局部：SetFacetParallelism 会整条替换 r.facetSem，若 defer 里再读
	// 字段，release 就可能发到**新**通道上——新通道里没有对应的 acquire，`<-sem`
	// 永远不返回（goroutine 泄漏 + 重建挂住）。获取与释放必须指向同一个通道。
	sem := r.facetSem

	var wg sync.WaitGroup
	for i := 0; i < chunks; i++ {
		start := i * facetChunk
		end := start + facetChunk
		if end > len(ids) {
			end = len(ids)
		}
		wg.Add(1)
		go func(i, start, end int) {
			defer wg.Done()
			// facetSem 是**全库共享**的并发上限：限制的是同时在飞的批查询数（连接池占用），
			// 不是"每次重建各开 4 个"。多个重建并发时它们共享这 4 个名额，因此不会因为
			// "每个重建都要 4 条连接"而把池抽干（池是 16 条）。
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs[i] = ctx.Err()
				return
			}
			defer func() { <-sem }()
			parts[i], errs[i] = facetCountsChunk(ctx, r.pool, ids[start:end])
		}(i, start, end)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	acc := make(map[domain.TagID]domain.FacetCount, 64)
	for _, part := range parts {
		mergeFacetCounts(acc, part)
	}
	return sortedFacetCounts(acc), nil
}

// facetCountsChunk 算一批（一条 SQL，不带 ORDER BY / LIMIT）。
func facetCountsChunk(ctx context.Context, q querier, ids []domain.ModelID) ([]domain.FacetCount, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT t.type, t.id, t.name, g.c FROM (
		     SELECT mt.tag_id AS tid, COUNT(*) AS c
		       FROM model_tags mt
		      WHERE mt.model_id IN (`+placeholders(len(ids))+`)
		      GROUP BY mt.tag_id) g
		   JOIN tags t ON t.id = g.tid`, idArgs(ids)...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: facet counts for models: %w", err)
	}
	defer rows.Close()
	out := make([]domain.FacetCount, 0, 64)
	for rows.Next() {
		var (
			c domain.FacetCount
			n int
		)
		if err := rows.Scan(&c.Type, &c.TagID, &c.Name, &n); err != nil {
			return nil, fmt.Errorf("mariadb: scan facet count: %w", err)
		}
		c.Count = n
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate facet counts: %w", err)
	}
	return out, nil
}

// mergeFacetCounts 把一批计数累加进 acc（同一个 tag 在不同批里各有一段计数）。
//
// 写成"后一批覆盖前一批"会把计数压成最后一批的数——批量大时表现为"徽标数字少了
// 一大截"，而单批数据集（小库、用例假件）完全看不出来。type/name 由 tags 表决定，
// 各批必然相同；仍按"取到就写"处理，避免依赖"批之间一定一致"这个隐含前提。
func mergeFacetCounts(acc map[domain.TagID]domain.FacetCount, part []domain.FacetCount) {
	for _, c := range part {
		prev, ok := acc[c.TagID]
		if !ok {
			acc[c.TagID] = c
			continue
		}
		prev.Count += c.Count
		acc[c.TagID] = prev
	}
}

// sortedFacetCounts 按 (type, name, tagId) 输出：适配器不定义语义顺序（截断与最终
// 排序在 app.MergeFacetCounts），这里只为确定性（同一份数据两次调用结果逐字节相同，
// 便于对照用例与缓存指纹）。
func sortedFacetCounts(acc map[domain.TagID]domain.FacetCount) []domain.FacetCount {
	out := make([]domain.FacetCount, 0, len(acc))
	for _, c := range acc {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].TagID < out[j].TagID
	})
	return out
}
