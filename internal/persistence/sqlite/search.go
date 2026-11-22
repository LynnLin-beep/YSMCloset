package sqlite

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/textnorm"
)

// facetLimit 是单个分面返回的计数条目上限（防止自定义标签过多时无界返回）。
const facetLimit = 200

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
	// groupKey 为 true 时在 id-only 投影里多带一列 gk（组键，表达式见 groupKeyExpr）。
	//
	// 谁需要：按**组**计数的分面——它的统计输入是未收敛的可见集（spec.Ungrouped），
	// 组数必须由 SQL 自己去重，见 facetCounts。
	// 谁不需要：列表/总数（收敛派生表里 rep_id 已经是一组一行）；空组库上的分面
	// （每行自成一组，"组数"就是"行数"，多算一列是纯浪费）；联想（它按 `IN (子查询)`
	// 取可见集，组键由外层 `JOIN models` 现算，见 suggestVisible）。
	groupKey bool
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
			if opts.groupKey {
				// 组键与收敛用的**同一个**表达式（groupKeyExpr）：分面数出来的组数必须
				// 与列表收敛出的行数逐条相等，复制一份改写就是两处漂移的开始。
				b.WriteString(`, ` + groupKeyExpr + ` AS gk`)
			}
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
func (r *modelRepo) SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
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

	// 游标与排序都作用在**收敛后**的行上（v 是收敛集，不是 models 表）。
	query := `SELECT v.* FROM ` + set + ` v`
	itemArgs := append([]any{}, args...)
	if spec.After != nil {
		query += ` WHERE (v.updated_at < ? OR (v.updated_at = ? AND v.id > ?))`
		itemArgs = append(itemArgs, spec.After.UpdatedAtMicro, spec.After.UpdatedAtMicro, string(spec.After.ModelID))
	}
	query += ` ORDER BY v.updated_at DESC, v.id ASC LIMIT ?`
	itemArgs = append(itemArgs, limit+1)

	rows, err := r.q.QueryContext(ctx, query, itemArgs...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: search models: %w", err)
	}

	type row struct {
		row          *modelRow
		capabilities string
		versions     int
	}
	collected := make([]row, 0, limit+1)
	for rows.Next() {
		var (
			capabilities string
			versions     int
		)
		scanned, err := scanModelRow(rows, &capabilities, &versions)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("sqlite: scan search row: %w", err)
		}
		collected = append(collected, row{row: scanned, capabilities: capabilities, versions: versions})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("sqlite: iterate search rows: %w", err)
	}
	rows.Close()

	ids := make([]domain.ModelID, len(collected))
	for i, c := range collected {
		ids[i] = c.row.model.ID
	}
	tags, err := r.tagsForModels(ctx, ids)
	if err != nil {
		return nil, err
	}

	items := make([]domain.ModelSummary, 0, len(collected))
	for _, c := range collected {
		summary := c.row.summary(tags[c.row.model.ID])
		summary.Capability = decodeCapability(c.capabilities)
		summary.VersionCount = c.versions
		if c.row.model.PublishedRevisionID == "" || summary.Capability.Static == domain.CapabilityUnavailable {
			summary.PreviewUnavailableReason = previewUnavailableReason
		}
		items = append(items, summary)
	}

	facets, err := r.facets(ctx, vis, spec)
	if err != nil {
		return nil, err
	}

	total, err := r.countVisible(ctx, vis, spec)
	if err != nil {
		return nil, err
	}

	return &domain.SearchResult{
		Items:         items,
		Facets:        facets,
		TotalEstimate: total,
		PolicyEpoch:   vis.PolicyEpoch,
	}, nil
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
// 计数口径（round 13 的裁决，取代 round 12 的"只数代表版本"）：
//
//	分面徽标 = 「加上这个筛选会得到多少个组」
//	         = 未收敛可见集（可见集 ∩ 关键词 ∩ 其它分面）里挂了该标签的不同组键数。
//
// 为什么不能用收敛后的集合：筛选在收敛**之前**生效（见 facetClause），所以
// "点下去能筛出的组数"是未收敛集合上的组数；只数代表版本行会把"仅挂在非代表版本上"
// 的标签压成 0，而点下去却能筛出 1 个模型——徽标与结果的数字互相矛盾。
//
// 两种形态（省掉空组库上的无谓代价）：
//   - 有组（grouped，即列表会收敛）：未收敛集合 + COUNT(DISTINCT v.gk)；
//   - 无组/逐版本：每行自成一组、组键唯一，COUNT(DISTINCT gk) ≡ COUNT(*)，继续用旧形状。
//
// 与 MariaDB 版的差异（仅性能形态，不涉语义）：MariaDB 把"未被筛选的分面"合成
// 一条聚合（facetGroups），SQLite 保持每个类型一条查询——SQLite 没有 9 位数的
// 关联表规模，省这点查询条数不值得多一层 SQL 生成逻辑；两条路径的**输入集合**
// 是同一份 visibleSetSQL、同一个组键表达式，因此计数结果逐条相同。
func (r *modelRepo) facetCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, typ domain.TagType) ([]domain.FacetCount, error) {
	// 口径跟随列表：spec 已经由 SearchVisible 规整过（探测到无组时会被置成 Ungrouped），
	// 所以 "!spec.Ungrouped" 恰好就是"这次请求的列表会按组收敛"。
	grouped := !spec.Ungrouped
	countExpr := `COUNT(DISTINCT mt.model_id)`
	setSpec := spec
	opts := visibleSetOpts{}
	if grouped {
		// 统计输入必须是未收敛集合，否则又回到"只数代表版本"。
		setSpec.Ungrouped = true
		opts.groupKey = true
		countExpr = `COUNT(DISTINCT v.gk)`
	}
	// skip=typ：本分面忽略自身筛选（其余条件不变）。
	set, args := visibleSetSQL(vis, setSpec, &typ, opts)

	var b strings.Builder
	b.WriteString(`SELECT t.id, t.type, t.name, ` + countExpr + ` AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id`)
	// 参数顺序必须与 SQL 文本里的占位符顺序一致。
	var qargs []any
	if grouped {
		// 组键就在派生表里（与收敛同一个表达式），直接 JOIN 进来按组去重。
		b.WriteString(` JOIN ` + set + ` v ON v.id = mt.model_id`)
		b.WriteString(` WHERE t.type = ?`)
		qargs = append(qargs, args...)
		qargs = append(qargs, string(typ))
	} else {
		b.WriteString(` WHERE t.type = ? AND mt.model_id IN (SELECT v.id FROM ` + set + ` v)`)
		qargs = append(qargs, string(typ))
		qargs = append(qargs, args...)
	}
	b.WriteString(`
	          GROUP BY t.id, t.type, t.name
	          ORDER BY c DESC, t.name ASC`)
	return r.tagCounts(ctx, b.String(), qargs, facetLimit)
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
// 口径（round 13 的裁决，取代 round 12 的"只数代表版本"）：与分面**逐条相同**——
//
//	计数 = 未收敛可见集里挂了该标签的不同组键数
//	     = 「加上这个筛选会得到多少个组」。
//
// 于是：`无关键词无筛选` 时联想计数与分面徽标恒等；只挂在旧版本上的标签重新可被发现
// （round 12 为了消除"联想 1 / 分面 0"把联想也改成只数代表版本，代价正是这类标签
// 在联想里彻底消失——病灶没除，只是换了个地方）。列表/总数的语义没有跟着变：
// 筛选仍命中任意版本，代表版本仍在命中集合里选（见 facetCounts 的说明）。
//
//   - grouped（库里有组，也就是默认检索会收敛）：可见集是**未收敛**形态，
//     组键由外层 `JOIN models m` 现算并去重（表达式与收敛同一份 groupKeyExpr）；
//   - !grouped（库里还没有任何组）：同一份未收敛可见集（此时它本来就是逐版本），
//     组键唯一 ⇒ 计数回到按行/按版本，且不必算组键列、也不必多这次 JOIN。
//
// 参数顺序必须与 SQL 文本里的占位符顺序一致：前缀 → 类型 → 可见集（子查询在 WHERE 里）。
func (r *modelRepo) suggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped bool) ([]domain.TagSuggestion, error) {
	// 复用 visibleSetSQL 而不是自己拼可见性条件：联想与分面/总数必须是同一份派生表，
	// 否则"同一个标签两个数字"的病根会重新长回来。
	// spec 只带 Ungrouped：联想没有关键词/分面筛选，前缀是 tags.canonical 上的条件。
	// 这里**不**要组键列：组键由下面的 `JOIN models m` 现算（同一个 groupKeyExpr），
	// 派生表只投影 id 更省事——多带一列却不用，只会让下一次改动判不清哪份是准的。
	set, setArgs := visibleSetSQL(vis, domain.SearchSpec{Ungrouped: true}, nil, visibleSetOpts{})

	// 组键由外层 JOIN models 现算（表达式与收敛同一份）；按行计数时连这次 JOIN 都省掉。
	countExpr := `COUNT(*)`
	modelJoin := ``
	if grouped {
		countExpr = `COUNT(DISTINCT ` + groupKeyExpr + `)`
		modelJoin = ` JOIN models m ON m.id = mt.model_id`
	}

	query := `SELECT t.id, t.type, t.name, ` + countExpr + ` AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id` + modelJoin + `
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
	// COUNT(*)（或 COUNT(DISTINCT 组键)）与原来的 COUNT(DISTINCT mt.model_id) 在按行计数时
	// 等价：结果按 t.id 分组，而 (model_id, tag_id) 是 model_tags 的主键，同一标签下
	// model_id 不会重复；按组计数时要去重的是组键，不是行。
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
	args := idArgs(ids)
	rows, err := r.q.QueryContext(ctx,
		`SELECT mt.model_id, t.id, t.type, t.name, t.canonical
		 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		 WHERE mt.model_id IN (`+placeholders(len(ids))+`)
		 ORDER BY t.type ASC, t.canonical ASC`, args...)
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
