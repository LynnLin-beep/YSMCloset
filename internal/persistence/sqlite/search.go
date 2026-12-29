package sqlite

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// groupKeyExpr 是组收敛的分组键：有组的按组，无组的每条自成一组。
//
// "model:<id>" 与 domain.ModelSummary.GroupKey 的未分组约定一致（ADR 0003 §3）：
// SQL 与 JSON 对"谁和谁是一组"给出同一个答案，未分组的历史数据不需要回填才能正确收敛。
//
// 方言：MariaDB 写 CONCAT('model:', m.id)，SQLite 用 '||'。两边都是"遇到 NULL 结果为
// NULL"，而 m.id 是主键非 NULL，所以结果集合完全一致。
const groupKeyExpr = `COALESCE(m.group_id, 'model:' || m.id)`

// representativeKey 是「代表版本」的可排序打包键，配合 MIN() 在一个 GROUP BY 里选出代表行。
//
// 为什么打包而不是窗口函数（与 MariaDB 版同一裁决，见 task-3-report §0）：窗口版必须
// 物化整个可见集、再按 (gk, version_sort…) 排序，`ORDER BY updated_at LIMIT` 因此失去
// 提前停止能力。打包键把"取最大版本号、同版本取最新、再同时间取最小 id"变成一次 MIN()
// 聚合，只保留一个索引友好的 PK 回表。
//
// 编码：两段各 19 位零填充的**补数**（INT64_MAX - x，x ≥ 0 ⇒ 仍是 19 位），再拼 id。
// 字符串比较是字典序，补数让"最大"变成"最小"：
//
//	MIN(补(version_sort) ‖ 补(updated_at) ‖ id)  ==  该组 version_sort 最大、
//	同值 updated_at 最大、再同值 id 最小的那一行（ADR 0003 §3 的完整规则）。
//
// 方言：MariaDB 用 CONCAT + LPAD(x, 19, '0')，SQLite 用 '||' + printf('%019d', x)。
// 两者对非负整数给出**逐字符相同**的 19 位十进制串，所以 MIN() 的选择结果一致；
// id 从第 39 个字符开始（19 + 19），两段定长，偏移是常量（见 representativeIDOffset）。
//
// version_sort 必须非负：负值会让补数越过 19 位（MariaDB 直接报 ERROR 1690 使整条
// 检索失败，SQLite 会算出一个比较结果没有意义的串）。因此 AssignGroup 在写库前拒绝负的
// versionSort（models.go 的 versionSort < 0 校验）。
//
// updated_at 没有同等守卫，如实说明：micro() 就是 `UnixMicro()`，**不做 clamp**。
// 现在没有任何写入路径能产出负的时间戳（时间来自系统时钟，且都在 1970 之后），
// 所以这里不假装守住；真出现负值时两个后端都不可靠（MariaDB 报错、SQLite 静默排错），
// 那是数据源损坏，该在写入侧查，而不是让收敛 SQL 悄悄容忍。
const representativeKey = `(printf('%019d', 9223372036854775807 - v.version_sort)
		|| printf('%019d', 9223372036854775807 - v.updated_at)
		|| v.id)`

// representativeIDOffset 是 representativeKey 里 id 的起始位置（1 基）。
const representativeIDOffset = 39

// visibleSetOpts 描述派生可见集的投影形态。
type visibleSetOpts struct {
	// summary 为 true 时投影整行模型（列表条目）并连接组、已发布版本（取预览能力）；
	// 为 false 时只投影 id，供计数与分面聚合使用（省掉回表与两次 JOIN）。
	//
	// 与 MariaDB 版的差异：那里还有一个 materialize 提示（`LIMIT <最大无符号整数>`），
	// 用来钉住优化器的派生表物化决策。SQLite 没有等价语法，也不需要：派生表被展平
	// 只会改变执行计划，不改变结果集（收敛聚合本身带 GROUP BY，语义上不可被消除）。
	summary bool
}

// collapsedGroupsSQL 返回「按组收敛」的聚合派生表：每组一行（代表版本 id + 可见版本数）。
//
// 形状（ADR 0003 §3；与 MariaDB 版逐段对应，仅方言不同）：
//
//	SELECT gk, COUNT(*) AS version_count, SUBSTRING(MIN(<打包键>), 39) AS rep_id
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
	b.WriteString(`(SELECT v.gk AS gk, COUNT(*) AS version_count,
		        SUBSTR(MIN(` + representativeKey + `), ` + strconv.Itoa(representativeIDOffset) + `) AS rep_id
		  FROM (SELECT m.id AS id, ` + groupKeyExpr + ` AS gk,
		               m.version_sort AS version_sort, m.updated_at AS updated_at` + visibleFrom + `
		         WHERE ` + where + `) v
		 GROUP BY v.gk)`)
	return b.String(), args
}

// hasAnyGroup 报告库里是否**存在任何**版本组（即有没有 models.group_id 非空的行）。
//
// 为什么需要这次探测（T11 实测的性能裁决）：收敛（按组聚合 + 主键回表）在"库里还没有
// 任何组"时是**恒等变换**——每行的组键都是 `model:<id>`，每组恰好一行，
// version_count 恒为 1——但代价不是恒等变换：同一请求里列表/计数/分面各算一次派生表，
// 每次都要全扫可见集再分组，`ORDER BY updated_at LIMIT` 因此失去提前停止能力
// （MariaDB 侧 20k 无组模型实测：默认收敛模式 p95 920–1074 ms，逐版本 143.6 ms）。
//
// 所以入口先做一次 EXISTS：整个库一个组都没有时直接走逐版本路径，结果逐字段不变。
// 探测与后续查询在**同一个事务**里（SearchVisible 只经由 Tx 调用），所以"此刻没有组"
// 这个判断与随后的结果集是同一快照，不会出现"探测 false 但查询时已有组"的错位。
//
// 走什么索引：`(group_id, version_sort)`（迁移 0006 的 idx_models_group_version）。
// SQLite 对 `WHERE group_id IS NOT NULL LIMIT 1` 可以用该索引做"从非 NULL 端往前找一行"，
// 见 task-4-report 里贴的 EXPLAIN QUERY PLAN。
func (r *modelRepo) hasAnyGroup(ctx context.Context) (bool, error) {
	var exists int
	if err := r.q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL LIMIT 1)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("sqlite: probe model groups: %w", err)
	}
	return exists != 0, nil
}

// visibleSetSQL 构造「可见集（默认按组收敛）」派生表，返回含外层括号的 SQL 与参数。
//
// 收敛语义（ADR 0003 §3、设计稿 §4.1；与 MariaDB 版同一条）：
//   - 可见性过滤先于收敛（见 collapsedGroupsSQL）；
//   - 游标、排序、LIMIT 都在这个派生表**之外**由调用方施加，因此分页按收敛后的行计算；
//   - 分面与总数复用同一份收敛集，列表条数与分面计数不会互相矛盾。
//
// 两种形态：
//   - summary：收敛 → 按 rep_id 主键回表取整行；
//   - id-only：只投影 rep_id，计数与分面用它，省掉回表与模型/组/版本三次 JOIN。
//
// spec.Ungrouped 为真时**完全不加收敛**（逐版本返回，兼容 ?grouped=false，也用于
// "库里没有任何组"的情况，见 SearchVisible 的探测）：形状与改动前的查询一致
// （ORDER BY updated_at + LIMIT 可提前停止），version_count 固定为 1——逐版本模式下
// 每行就是它自己，收敛信息没有意义，为它多扫一遍全量可见集不值得。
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
		b.WriteString(` WHERE ` + where + `)`)
		return b.String(), args
	}

	groups, args := collapsedGroupsSQL(vis, spec, skip)
	if !opts.summary {
		// rep_id 就是 id：计数与分面不需要回表。
		return `(SELECT grp.rep_id AS id FROM ` + groups + ` grp)`, args
	}

	// MariaDB 在这里用 STRAIGHT_JOIN 钉住"先聚合、再回表"的顺序；SQLite 没有连接顺序提示，
	// 但它没有 MariaDB 那种"把半连接改写回外层"的退化路径，按主键回表是唯一可用计划
	// （grp 是聚合结果，必须物化）。顺序对结果没有影响，只影响计划，因此不加提示。
	var b strings.Builder
	b.WriteString(`(SELECT ` + modelRowColumns + `, COALESCE(pr.capabilities, '{}') AS capabilities,
			grp.version_count AS version_count
		  FROM ` + groups + ` grp
		  JOIN models m ON m.id = grp.rep_id
		  JOIN sources s ON s.id = m.source_id
		  LEFT JOIN model_groups g ON g.id = m.group_id
		  LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id)`)
	return b.String(), args
}

// SearchVisible 返回当前可见集合内的一页结果，并计算分面。
//
// 语义（设计稿 §4.1；与 MariaDB 版逐条一致）：
//   - 关键词 = FTS5 前缀（PrefixTerms）+ 规范化字面子串（CJKLiterals，LIKE '%…%'），两组之间 AND。
//   - 分面筛选：同一类型多选为 OR，类型之间为 AND。
//   - 分面计数忽略自身分面的筛选，保留关键词与其他分面，且只统计可见集合。
//   - 默认按组收敛（同组只出代表版本，见 visibleSetSQL）；spec.Ungrouped 时逐版本。
//   - 库里一个组都没有时**不收敛**（探测见 hasAnyGroup）：那是恒等变换，白付三次聚合。
//   - 排序固定 updated_at DESC, model_id ASC；返回 Limit+1 条供调用方判页
//     （NextCursor 由 search 包的游标编解码器生成，持久层不持有该逻辑）。
//   - spec.SkipFacets / spec.SkipTotal 是分面/总数缓存命中路径的产物（设计稿 §10.5）：
//     置真时**根本不发**对应的查询（分面查询 / 计数），Facets 与 TotalEstimate 返回零值，
//
// 两条读路径（§14.2）：
//   - **物化组头**（默认）：resolveGroupHeads 用 is_group_head 索引取代表版本，
//     回退集 H 兜住"头不可见"的组；
//   - **现算收敛**（collapsedGroupsSQL，YSMCLOSET_GROUP_HEAD=0 或 H 过大时）：改动前的唯一实现，
//     保留为参考实现与退化路径。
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
		// 同一事务快照下取不回某一行说明前提不成立（并发改了可见性 / 行被删）。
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
// 这是 §14 之前唯一的实现，现在保留为：YSMCLOSET_GROUP_HEAD=0 的退化路径、回退集过大时的退路，
// 以及对照用例里的参考实现（§14.2："结果必须与逐版本可见集 + 收敛逐字段相等"）。
//
//	只返回 Items。形状用例 TestSearchSkipFlagsIssueOnlyListQuery 钉住这一点。
func (r *modelRepo) searchVisibleCollapsed(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	// 探测只在"本来要收敛"时才做：spec.Ungrouped 已经为真（?grouped=false）时不需要
	// 知道库里有没有组——那本来就是逐版本路径。与 MariaDB 版同形：两个原因，一是省掉
	// 这条快路径上一次多余的往返，二是不让一次**与本次请求无关**的探测失败把旧快路径
	// 拖下水（探测出错只应影响依赖它的那条路径）。
	//
	// 探测结果落在局部副本上（值类型），三处派生表（列表/计数/分面）共用同一份 spec，
	// 因此每个请求只探一次。
	if !spec.Ungrouped {
		grouped, err := r.hasAnyGroup(ctx)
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
	// 提前停止，套上窗口就会整表物化。
	// 游标与排序都作用在收敛后的行上（v 是收敛集，不是 models 表）。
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
		return nil, fmt.Errorf("sqlite: search models: %w", err)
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
			return nil, fmt.Errorf("sqlite: scan search row: %w", err)
		}
		if merged && !hasTotal {
			total, hasTotal = rowTotal, true
		}
		collected = append(collected, searchedRow{row: scanned, capabilities: capabilities, versions: versions})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("sqlite: iterate search rows: %w", err)
	}
	rows.Close()

	items, err := r.buildSummaries(ctx, collected)
	if err != nil {
		return nil, err
	}

	// SkipFacets 是缓存命中路径（设计稿 §10.5）：分面由缓存层回填，所以这里
	// **一条分面查询都不发**——不是"发了不用"，而是根本不发（SQL 形状断言钉住）。
	// 五条分面各自要重扫一遍可见集，正是 §10 要砍掉的那部分。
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
		       9223372036854775807 - CAST(SUBSTR(g.k, ` + strconv.Itoa(representativeUpdatedAtOffset) + `, 19) AS INTEGER) AS updated_at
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
// 这是**快照构建**，所以不带游标、不带窗口、不带 LIMIT：整份列表只在每个键的 TTL/代次
// 边界上算一次，命中路径按游标下标切片（见 app/searchcache.go）。仍然复刻 SearchVisible
// 的同一条"库里没有组就跳过收敛"探测：那时收敛是恒等映射，白付一次 GROUP BY。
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
		grouped, err := r.hasAnyGroup(ctx)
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
		return nil, nil, nil, fmt.Errorf("sqlite: list representative ids: %w", err)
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
			return nil, nil, nil, fmt.Errorf("sqlite: scan representative id: %w", err)
		}
		ids = append(ids, id)
		counts = append(counts, int32(count))
		micros = append(micros, updated)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite: iterate representative ids: %w", err)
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
		grouped, err := r.hasAnyGroup(ctx)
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
		return nil, fmt.Errorf("sqlite: models by ids: %w", err)
	}
	defer rows.Close()

	byID := make(map[domain.ModelID]searchedRow, len(ids))
	for rows.Next() {
		var capabilities string
		scanned, err := scanModelRow(rows, &capabilities)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan model by id: %w", err)
		}
		// versions 留 0：组口径的版本数在这里算不出来（见 searchedRow 注释）。
		byID[scanned.model.ID] = searchedRow{row: scanned, capabilities: capabilities}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate models by ids: %w", err)
	}
	// 按传入顺序重排（IN 查询的行序由优化器决定，不能当契约用）。
	out := make([]searchedRow, 0, len(byID))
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
		return 0, fmt.Errorf("sqlite: count visible models: %w", err)
	}
	return n, nil
}

// facets 计算五个分面；每个分面忽略自身筛选。
func (r *modelRepo) facets(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (domain.Facets, error) {
	var out domain.Facets
	for _, typ := range domain.FacetTypes {
		typ := typ
		counts, err := r.facetCounts(ctx, vis, spec, typ)
		if err != nil {
			return domain.Facets{}, err
		}
		switch typ {
		case domain.TagAuthor:
			out.Author = counts
		case domain.TagWork:
			out.Work = counts
		case domain.TagCharacter:
			out.Character = counts
		case domain.TagRating:
			out.Rating = counts
		case domain.TagCustom:
			out.Custom = counts
		}
	}
	return out, nil
}

// facetCounts 统计某个分面的计数：忽略该类型自身的筛选，保留关键词与其他分面。
//
// 可见集与列表同源（含默认的按组收敛）：分面因此按"组"计数，而不是按版本，
// 否则列表 1 条、分面却数出 3 个（ADR 0003 §3）。
//
// 与 MariaDB 版的差异（仅性能形态，不涉语义）：MariaDB 把"未被筛选的分面"合成
// 一条聚合（facetGroups），SQLite 保持每个类型一条查询——SQLite 没有 9 位数的
// 关联表规模，省这点查询条数不值得多一层 SQL 生成逻辑；两条路径的**输入集合**
// 是同一份 visibleSetSQL，因此计数结果逐条相同。
func (r *modelRepo) facetCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, typ domain.TagType) ([]domain.FacetCount, error) {
	// skip=typ：本分面忽略自身筛选（其余条件不变）。
	set, args := visibleSetSQL(vis, spec, &typ, visibleSetOpts{})
	// 末尾的 LIMIT ? 由 tagCounts 追加参数（它是分面/联想共用的辅助）。
	//
	// 这里原来**没有** LIMIT ——tagCounts 每次都追加上限参数，但这条 SQL 里没有占位符，
	// 参数被驱动静默忽略，于是 SQLite 的分面从来不截断（MariaDB 侧一直按 ROW_NUMBER
	// 截到 domain.FacetLimit）。§13 的单遍等价用例（201 个同类型标签）把这条既有缺陷
	// 照了出来：两条后端对同一个库返回不同的条数。补上占位符后两边口径一致。
	query := `SELECT t.id, t.type, t.name, COUNT(DISTINCT mt.model_id) AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id
	          WHERE t.type = ?
	            AND mt.model_id IN (SELECT v.id FROM ` + set + ` v)
	          GROUP BY t.id, t.type, t.name
	          ORDER BY c DESC, t.name ASC
	          LIMIT ?`
	qargs := append([]any{string(typ)}, args...)
	return r.tagCounts(ctx, query, qargs, domain.FacetLimit)
}

// SuggestVisible 返回可见集合内的标签联想。
//
// 计数口径与检索同源：库里有组（也就是默认检索会收敛）时按**组**计数，否则按版本。
// 模式由适配器自己探测（与 SearchVisible 完全同一个探测、同一份可见集），原因见
// suggestVisible；端口签名里没有 SearchSpec，因此联想没有独立的 grouped 开关——
// 它跟随"默认检索"的口径，这正是"联想数字与分面徽标必须相等"所要求的。
func (r *modelRepo) SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	grouped, err := r.hasAnyGroup(ctx)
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
// 参数顺序必须与 SQL 文本里的占位符顺序一致：前缀 → 类型 → 可见集。
func (r *modelRepo) suggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped bool) ([]domain.TagSuggestion, error) {
	// 复用 visibleSetSQL 而不是自己拼可见性条件：联想与分面/总数必须是同一份派生表，
	// 否则"同一个标签两个数字"的病根会重新长回来。
	// spec 只带 Ungrouped：联想没有关键词/分面筛选，前缀是 tags.canonical 上的条件。
	set, setArgs := visibleSetSQL(vis, domain.SearchSpec{Ungrouped: !grouped}, nil, visibleSetOpts{})

	query := `SELECT t.id, t.type, t.name, COUNT(*) AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id
	          WHERE t.canonical LIKE ? ESCAPE '\'`
	// 前缀归一必须与 canonical 同源：canonical 就是 textnorm.Normalize 的产物
	// （NFKC + casefold + 空白折叠）。用 strings.ToLower 只能折叠 ASCII，"ＭＩＫＵ"
	// 会变成 "ｍｉｋｕ" 而永远命中不了 canonical "miku" —— 同一份前缀在 SQLite 与
	// MariaDB 上会给出不同联想（parity 用例钉住这一点）。
	args := []any{escapeLike(textnorm.Normalize(prefix)) + "%"}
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
		return nil, fmt.Errorf("sqlite: suggest tags: %w", err)
	}
	defer rows.Close()
	out := []domain.TagSuggestion{}
	for rows.Next() {
		var (
			s domain.TagSuggestion
			n int
		)
		if err := rows.Scan(&s.TagID, &s.Type, &s.Name, &n); err != nil {
			return nil, fmt.Errorf("sqlite: scan suggestion: %w", err)
		}
		s.Count = n
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate suggestions: %w", err)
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

// keywordClause 生成关键词条件：FTS5 前缀 + CJK/短词字面子串，两组之间 AND。
func keywordClause(spec domain.SearchSpec) (string, []any) {
	var parts []string
	var args []any

	if match := ftsMatchExpression(spec.PrefixTerms); match != "" {
		parts = append(parts, `m.rowid IN (SELECT rowid FROM models_fts WHERE models_fts MATCH ?)`)
		args = append(args, match)
	}
	for _, lit := range spec.CJKLiterals {
		lit = strings.TrimSpace(lit)
		if lit == "" {
			continue
		}
		pattern := "%" + escapeLike(lit) + "%"
		parts = append(parts, `(m.search_key LIKE ? ESCAPE '\' OR m.display_name LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
}

// ftsMatchExpression 把前缀词元转成 FTS5 表达式："mik" ⇒ "mik"*。
//
// 词元一律加引号转义，防止 -、*、引号等被解释为 FTS5 语法（注入面收敛）。
func ftsMatchExpression(terms []string) string {
	parts := make([]string, 0, len(terms))
	for _, term := range terms {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(term, `"`, `""`)+`"*`)
	}
	return strings.Join(parts, " AND ")
}

// facetClause 生成分面筛选条件：同一类型内 OR，类型之间 AND。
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
			`EXISTS (SELECT 1 FROM model_tags fct WHERE fct.model_id = m.id AND fct.tag_id IN (`+placeholders(len(ids))+`))`)
		args = append(args, idArgs(ids)...)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, " AND "), args
}

// escapeLike 转义 LIKE 通配符，保证关键词按字面匹配。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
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
		return nil, fmt.Errorf("sqlite: tags for models: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			modelID domain.ModelID
			t       domain.Tag
		)
		if err := rows.Scan(&modelID, &t.ID, &t.Type, &t.Name, &t.Canonical); err != nil {
			return nil, fmt.Errorf("sqlite: scan model tag: %w", err)
		}
		out[modelID] = append(out[modelID], t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate model tags: %w", err)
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
//   - **先只按 mt.tag_id 分组、再 JOIN tags 补 type/name**：把 JOIN 放进分组内会让
//     GROUP BY 的三列都变成字符串（含 t.name），MariaDB 侧实测要多做一次长键 filesort
//     （1000 个 id 从 5.6 ms 涨到 10.5 ms，Fix round 1）；SQLite 跟随同一形状，两个后端的
//     结果与执行形状保持同构；
//   - COUNT(*) 与 COUNT(DISTINCT mt.model_id) 等价：(model_id, tag_id) 是主键，
//     同一标签下 model_id 天然唯一，前者省掉去重开销；
//   - **不带 ORDER BY / LIMIT**：合并在跨批相加之后做，这里先排序只会每批白付一次
//     filesort，先截断则会让跨批计数变少；
//   - 不做可见性过滤：id 已来自可见代表集（见 ports.go 的契约）。
//
// **分批下沉到适配器**（与 MariaDB 版同一契约，见 ports.go）：调用方传整份 id，
// 这里按 facetChunk 切批、跨批相加、按 (type,name,tagId) 输出。SQLite 没有并行收益
// （单写者、读也走同一连接池），所以这里串行——但**切批与合并口径必须与 MariaDB 相同**，
// 否则同一条请求在两个后端上会得到不同的分面（parity 会红）。
func (r *modelRepo) FacetCountsForModels(ctx context.Context, ids []domain.ModelID) ([]domain.FacetCount, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	acc := make(map[domain.TagID]domain.FacetCount, 64)
	for start := 0; start < len(ids); start += facetChunk {
		end := start + facetChunk
		if end > len(ids) {
			end = len(ids)
		}
		part, err := facetCountsChunk(ctx, r.q, ids[start:end])
		if err != nil {
			return nil, err
		}
		mergeFacetCounts(acc, part)
	}
	return sortedFacetCounts(acc), nil
}

// facetChunk 是分面分批的批大小：单批一次 IN 列表，批之间互不依赖。
//
// 为什么是 1000：
//   - 绑定参数上限：SQLITE_MAX_VARIABLE_NUMBER 是 32766，逐版本 50k 库若一条 IN 到底
//     会直接 "too many SQL variables"（整次重建退路，比不做还慢）；
//   - 批 1000 的单批临时表只有 1000 行、峰值内存更平滑；批大小对总耗时几乎无影响
//     （MariaDB 侧实测 1000 vs 2500 在 4 并发下 84.2 vs 86.4 ms）。
const facetChunk = 1000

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
		return nil, fmt.Errorf("sqlite: facet counts for models: %w", err)
	}
	defer rows.Close()
	out := make([]domain.FacetCount, 0, 64)
	for rows.Next() {
		var (
			c domain.FacetCount
			n int
		)
		if err := rows.Scan(&c.Type, &c.TagID, &c.Name, &n); err != nil {
			return nil, fmt.Errorf("sqlite: scan facet count: %w", err)
		}
		c.Count = n
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate facet counts: %w", err)
	}
	return out, nil
}

// mergeFacetCounts 把一批计数累加进 acc（同一个 tag 在不同批里各有一段计数）。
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
// 排序在 app.MergeFacetCounts），这里只为确定性。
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
