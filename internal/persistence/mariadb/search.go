package mariadb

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
	// groupKey 为 true 时在 id-only 投影里多带一列 gk（组键，表达式见 groupKeyExpr）。
	//
	// 谁需要：按**组**计数的分面——它的统计输入是未收敛的可见集（spec.Ungrouped），
	// 组数必须由 SQL 自己去重，见 facetGroupCounts。
	// 谁不需要：列表/总数（收敛派生表里 rep_id 已经是一组一行）；空组库上的分面
	// （每行自成一组，"组数"就是"行数"，多算一列是纯浪费）；联想（它按 `IN (子查询)`
	// 取可见集，组键由外层 `JOIN models` 现算，见 suggestVisible）。
	groupKey bool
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
//   - 总数复用同一份收敛集，列表条数与总数不会互相矛盾；分面复用同一份**可见集**，
//     但取未收敛形态并 `COUNT(DISTINCT 组键)`（round 13 的口径：分面数的是"加上这个
//     筛选会得到多少个组"，而筛选在收敛之前生效，见 facetGroupCounts）。
//     两种形态用的是同一个 searchWhere 与同一个 groupKeyExpr，所以组数与列表条数一致。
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
			if opts.groupKey {
				// 组键与收敛用的**同一个**表达式（groupKeyExpr）：分面/联想数出来的
				// 组数必须与列表收敛出的行数逐条相等，复制一份改写就是两处漂移的开始。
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

// SearchVisible 返回当前可见集合内的一页结果，并计算分面。
//
// 语义（设计稿 §4.1；与 sqlite 版逐条一致）：
//   - 关键词 = 词元表前缀匹配（PrefixTerms）+ 字面二元组包含（CJKLiterals），两组之间 AND。
//   - 分面筛选：同一类型多选为 OR，类型之间为 AND。
//   - 分面计数忽略自身分面的筛选，保留关键词与其他分面，且只统计可见集合；
//     计数口径是"加上这个筛选会得到多少个组"（未收敛集合上按组键去重，见 facetGroupCounts）。
//   - 默认按组收敛（同组只出代表版本，见 visibleSetSQL）；spec.Ungrouped 时逐版本。
//   - 排序固定 updated_at DESC, model_id ASC；返回 Limit+1 条供调用方判页
//     （NextCursor 由 search 包的游标编解码器生成，持久层不持有该逻辑）。
//
// 库还没回填（`models.group_id` 全为 NULL）时跳过收敛：此时每行自成一组，收敛是**恒等映射**，
// 而分组派生表要在一条请求里算多次（列表/总数；分面在无组时也不再去重组键），
// 在刚升级的库上是纯粹的浪费（实测 20k 无组库 p95 从 920 ms 降到与 `grouped=false` 同档，
// 见报告 Fix round 6）。探测**每条请求只做一次**，三条查询共用同一个决定；
// `spec` 是值拷贝，调用方不受影响。
func (r *modelRepo) SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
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
		return nil, fmt.Errorf("mariadb: search models: %w", err)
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
			return nil, fmt.Errorf("mariadb: scan search row: %w", err)
		}
		collected = append(collected, row{row: scanned, capabilities: capabilities, versions: versions})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("mariadb: iterate search rows: %w", err)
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
	var out domain.Facets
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
// 计数口径（round 13 的裁决，取代 round 12 的"只数代表版本"）：
//
//	分面徽标 = 「加上这个筛选会得到多少个组」
//	         = 未收敛可见集（可见集 ∩ 关键词 ∩ 其它分面）里挂了该标签的不同组键数。
//
// 为什么不能用收敛后的集合：筛选在收敛**之前**生效（见 facetClause），所以
// "点下去能筛出的组数"是未收敛集合上的组数；只数代表版本行会把"仅挂在非代表版本上"
// 的标签压成 0，而点下去却能筛出 1 个模型——徽标与结果的数字互相矛盾。
// 这也是"联想计数 == 分面计数"的来源：两者数同一批行、用同一个组键表达式。
//
// 两种形态（省掉空组库上的无谓代价）：
//   - 有组（grouped，即列表会收敛）：未收敛集合 + COUNT(DISTINCT v.gk)；
//   - 无组/逐版本：每行自成一组、组键唯一，COUNT(DISTINCT gk) ≡ COUNT(*)，
//     继续用旧形状（不投影组键列，也不做 DISTINCT）。
//
// SQL 形状（三处都是为了把「每个关联一行」变成「每个标签一行」）：
//  1. 可见集写成**派生表 v 并 JOIN**，而不是 `mt.model_id IN (子查询)`。
//     这是整条查询快慢的分水岭：IN 子查询会被逐行重算（实测 'mik' 前缀的分面
//     查询扫描 5,369,234 行 / 985 ms），派生表只物化一次（13 ms）。
//  2. 最内层只 GROUP BY mt.tag_id，不 JOIN tags —— 避免为每个关联行回查一次 tags；
//     聚合结果（几百行）再 JOIN tags 补 type/name。
//  3. 用 ROW_NUMBER() 按类型排名并截断到 facetLimit，保持「每类型最多 200 条、
//     按 COUNT 降序、同数按 name 升序」的原语义。
//
// 计数用 COUNT(*)/COUNT(DISTINCT v.gk) 而不是 COUNT(DISTINCT mt.model_id)：
// model_tags 的主键是 (model_id, tag_id)，同一 tag_id 下 model_id 天然唯一，
// 按行计数时两者等价而前者省掉去重开销；按组计数时 gk 才是要去重的那一维。
func (r *modelRepo) facetGroupCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, group facetGroup) ([]domain.FacetCount, error) {
	// 口径跟随列表：spec 已经由 SearchVisible 规整过（探测到无组时会被置成 Ungrouped），
	// 所以 "!spec.Ungrouped" 恰好就是"这次请求的列表会按组收敛"。
	grouped := !spec.Ungrouped
	countExpr := `COUNT(*)`
	setSpec := spec
	opts := visibleSetOpts{materialize: true}
	if grouped {
		// 统计输入必须是未收敛集合，否则又回到"只数代表版本"。
		setSpec.Ungrouped = true
		opts.groupKey = true
		countExpr = `COUNT(DISTINCT v.gk)`
	}
	// 可见集与列表同源（同一个 searchWhere + 同一个组键表达式）。
	set, args := visibleSetSQL(vis, setSpec, group.skip, opts)

	// 占位符顺序 = 派生表里的可见集条件 → 类型限定 → 每类型条数上限。
	qargs := make([]any, 0, len(args)+len(group.types)+1)
	qargs = append(qargs, args...)

	var b strings.Builder
	b.WriteString(`SELECT y.type, y.id, y.name, y.c FROM (
		SELECT t.type AS type, t.id AS id, t.name AS name, g.c AS c,
		       ROW_NUMBER() OVER (PARTITION BY t.type ORDER BY g.c DESC, t.name ASC) AS rn
		  FROM (SELECT mt.tag_id AS tid, ` + countExpr + ` AS c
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
	qargs = append(qargs, normalizeLimit(facetLimit))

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
// 口径（round 13 的裁决，取代 round 12 的"只数代表版本"）：与分面**逐条相同**——
//
//	计数 = 未收敛可见集里挂了该标签的不同组键数
//	     = 「加上这个筛选会得到多少个组」。
//
// 于是：`无关键词无筛选` 时联想计数与分面徽标恒等；只挂在旧版本上的标签重新可被发现
// （round 12 为了消除"联想 1 / 分面 0"把联想也改成只数代表版本，代价正是这类标签
// 在联想里彻底消失——病灶没除，只是换了个地方）。列表/总数的语义没有跟着变：
// 筛选仍命中任意版本，代表版本仍在命中集合里选（见 facetGroupCounts 的说明）。
//
//   - grouped（库里有组，也就是默认检索会收敛）：可见集 = visibleSetSQL 的**未收敛**
//     形态（只投影 id），组键由外层 `JOIN models m` 现算并去重成组数；
//   - !grouped（库里还没有任何组）：同一份未收敛可见集（此时它本来就是逐版本），
//     组键唯一 ⇒ 计数回到按行/按版本，且不必算组键列。
//
// 候选集语义不变：仍然是"canonical 前缀命中 + 至少一个可见命中 + 类型过滤"，排序
// 与截断也不变（计数降序、name 升序、LIMIT）。
//
// 形状与 facets 同源（同一份 visibleSetSQL），但这里用 `IN (子查询)` 而不是 `JOIN 派生表`：
// 派生表（按组键去重用的未收敛可见集）没有索引，JOIN 进来会被
// 优化器当成"无键派生表 + BNL join"在 mt 的每一行上重扫——实测 5,000 模型 / 100 组 /
// 200 标签：JOIN 形状 59 ms，IN 子查询形状 10.7 ms（结果逐字节相同）。IN 让可见集只物化
// （MATERIALIZED）一次再逐行探测，tags → model_tags 的前缀顺序则由 STRAIGHT_JOIN 固定
// （EXPLAIN 中 mt 是 `type=ref key=idx_model_tags_tag ref=t.id`），联想仍由前缀驱动，
// 没有退化成全表收敛。
// 组键因此不是从可见集里取，而是由外层 `JOIN models m` 现算——用的是**同一个**
// groupKeyExpr，所以去重结果与收敛用的组键逐字节一致。
// 为什么必须固定顺序：tags 上的前缀过滤通常只剩 1~2 个标签，先按 tag_id 取到这些标签的
// 关联行（远小于全表），再逐行探测可见集；反过来让优化器自由选择时，它会从 model_tags
// 全表出发、对每行探测可见集，实测 340 ms → 10 ms。
func (r *modelRepo) suggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped bool) ([]domain.TagSuggestion, error) {
	// 复用 visibleSetSQL 而不是自己拼可见性条件：联想与分面/总数必须是同一份派生表，
	// 否则"同一个标签两个数字"的病根会重新长回来。materialize 与 facets 一致。
	// spec 只带 Ungrouped：联想没有关键词/分面筛选，前缀是 tags.canonical 上的条件。
	// 这里**不**要组键列：组键由下面的 `JOIN models m` 现算（同一个 groupKeyExpr），
	// 派生表只投影 id 更省事——多带一列却不用，只会让下一次改动判不清哪份是准的。
	set, setArgs := visibleSetSQL(vis, domain.SearchSpec{Ungrouped: true}, nil,
		visibleSetOpts{materialize: true})

	// 组键由外层 JOIN models 现算（表达式与收敛同一份）；按行计数时连这次 JOIN 都省掉。
	countExpr := `COUNT(*)`
	modelJoin := ``
	if grouped {
		countExpr = `COUNT(DISTINCT ` + groupKeyExpr + `)`
		modelJoin = ` JOIN models m ON m.id = mt.model_id`
	}

	query := `SELECT STRAIGHT_JOIN t.id, t.type, t.name, ` + countExpr + ` AS c
	          FROM tags t
	          JOIN model_tags mt ON mt.tag_id = t.id` + modelJoin + `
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
	// COUNT(*)（或 COUNT(DISTINCT 组键)）与原来的 COUNT(DISTINCT mt.model_id) 在按行计数时
	// 等价：结果按 t.id 分组，而 (model_id, tag_id) 是 model_tags 的主键，同一标签下
	// model_id 不会重复；按组计数时要去重的是组键，不是行。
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
	args := idArgs(ids)
	rows, err := r.q.QueryContext(ctx,
		`SELECT mt.model_id, t.id, t.type, t.name, t.canonical
		 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		 WHERE mt.model_id IN (`+placeholders(len(ids))+`)
		 ORDER BY t.type ASC, t.canonical ASC`, args...)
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
