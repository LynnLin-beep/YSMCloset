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
//
// **只有这一处定义**：读路径（收敛、分面、联想）与写路径（model_group_tags 的重算：
// group_tags.go 的 groupTagModelKey / recomputeGroupTags）都用 groupKeySQL 生成，
// 因为索引里存的 group_key 就是这个表达式的产物——表达式漂移一个字符，
// 读路径的 JOIN 就会全部落空，而错误表现只是"分面全是 0"，没有任何报错。
var groupKeyExpr = groupKeySQL("m")

// groupKeySQL 返回表别名 alias 上的组键表达式（与 groupKeyExpr 同一个定义）。
func groupKeySQL(alias string) string {
	return `COALESCE(` + alias + `.group_id, CONCAT('model:', ` + alias + `.id))`
}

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

// collapsedGroupKeysSQL 返回「收敛后的组键集合」派生表：每组一行，只投影组键 gk。
//
// 与 collapsedGroupsSQL 是**同一个收敛定义**（同一个 searchWhere、同一个 groupKeyExpr、
// 同一份"可见性过滤先于收敛"），区别只在投影：
//
//   - 列表需要代表版本（MIN(打包键) + 回表）与版本数；
//   - 分面/联想的计数输入只需要"哪些组可见"——组数由 JOIN model_group_tags 后 COUNT(*)
//     得出，代表版本与版本数在这里是纯开销（每行一次 60 字节打包串的 MIN 比较）。
//
// 所以这是一条更轻的收敛查询，而不是第二套收敛语义：能被它数出来的组，恰好就是列表
// 里会出现的那几行（同一个 WHERE、同一个组键表达式）。
func collapsedGroupKeysSQL(vis domain.VisibilityFilter, spec domain.SearchSpec, skip *domain.TagType) (string, []any) {
	where, args := searchWhere(vis, spec, skip)

	var b strings.Builder
	b.WriteString(`(SELECT v.gk AS gk
		  FROM (SELECT ` + groupKeyExpr + ` AS gk` + visibleFrom + `
		         WHERE ` + where + `) v
		 GROUP BY v.gk)`)
	return b.String(), args
}

// visibleSetSQL 构造「可见集（默认按组收敛）」派生表，返回含外层括号的 SQL 与参数。
//
// 收敛语义（ADR 0003 §3、设计稿 §4.1）：
//   - 可见性过滤先于收敛（见 collapsedGroupsSQL）；
//   - 游标、排序、LIMIT 都在这个派生表**之外**由调用方施加，因此分页按收敛后的行计算；
//   - 总数复用同一份收敛集，列表条数与总数不会互相矛盾；分面/联想的"组数"复用
//     **同一个收敛定义**（collapsedGroupKeysSQL 的组键集合）再 JOIN 组标签索引
//     （round 13-A2：口径仍是"加上这个筛选会得到多少个组"，只是不再每请求现算去重）。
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
			// 只投影 id：计数与分面聚合不回头表，也不需要组键列（按组计数走
			// collapsedGroupKeysSQL 的收敛集合，见 facetGroupCounts）。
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

// SearchVisible 返回当前可见集合内的一页结果，并计算分面。
//
// 语义（设计稿 §4.1；与 sqlite 版逐条一致）：
//   - 关键词 = 词元表前缀匹配（PrefixTerms）+ 字面二元组包含（CJKLiterals），两组之间 AND。
//   - 分面筛选：同一类型多选为 OR，类型之间为 AND。
//   - 分面计数忽略自身分面的筛选，保留关键词与其他分面，且只统计可见集合；
//     计数口径是"加上这个筛选会得到多少个组"（可见组 JOIN model_group_tags，见 facetGroupCounts）。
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

	// 列表与总数**合并成一次扫描**（只在按组收敛的路径上）：收敛派生表本来就带 GROUP BY、
	// 必须整份物化，窗口函数在它上面算 COUNT(*) 是顺手的事——省掉第二次全量扫描。
	// 逐版本路径（空组库 / grouped=false）不合并：那条路径靠 `ORDER BY updated_at LIMIT`
	// 提前停止，套上窗口就会整表物化（深翻页实测见报告）。
	merged := !spec.Ungrouped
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

	type row struct {
		row          *modelRow
		capabilities string
		versions     int
	}
	collected := make([]row, 0, limit+1)
	// total 由窗口列带出来（合并路径）；没有行时（游标已越过末页 / 空结果）再补一条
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

	if !hasTotal {
		// 合并路径没有行（空结果或游标已越过末页）：此时窗口列带不出 total，补一次
		// 计数。正常浏览（有行）不会走到这里。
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
	// 含不可见成员的组键（H）**每请求算一次**：各分面分组共用，修正段按它切分可见组
	// （见 hiddenGroupKeys）。超过 hiddenGroupCap 时整次请求退回精确路径。
	hidden, err := r.hiddenGroupKeys(ctx, vis)
	if err != nil {
		return domain.Facets{}, err
	}
	indexUsable := !spec.Ungrouped && len(hidden) <= hiddenGroupCap
	if !indexUsable {
		hidden = nil // 精确路径用不到 H；置空也让下游判定只依赖 indexUsable
	}

	var out domain.Facets
	for _, group := range facetGroups(spec.Filters) {
		counts, err := r.facetGroupCounts(ctx, vis, spec, group, indexUsable, hidden)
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

// hiddenGroupCap 是"用索引 + 修正"路径能接受的最大不可见组数。
//
// 超过它就把整次请求退回精确路径：修正段是"这些组逐版本算"，组数太多时它的成本会
// 追上全量现算（round 13-A 的形状），而换来的是同一份语义——上限只是性能开关。
// 256 的依据：基准库 5,000 组里约 150 组含不可见成员（3% 受限模型），余量足够；
// 真正"半库都不可见"的库本来就该走精确路径。
const hiddenGroupCap = 1024

// hiddenGroupKeys 返回 H：**含不可见版本**的组键集合（对当前主体），最多 cap+1 条。
//
// 为什么分面/联想需要它：组标签索引（model_group_tags）是可见性无关的组级集合，
// 它只回答"这个组持有该标签"，不回答"持有它的版本对这个主体是否可见"。
// 对 H 里的组，索引会把不可见版本上的标签算进徽标——那违反本库的 ACL 口径
// （不可见 = 不存在，见 visibility.go 顶部），也泄露"存在带某标签的隐藏版本"。
// 所以计数 SQL 把可见组切成两半：
//   - 不在 H 里：组内版本全可见，索引与逐版本统计等价 → COUNT(*)；
//   - 在 H 里：逐版本精确（可见版本 ⋈ model_tags，按组键去重）。
//
// 为什么在 Go 里取一次、再作为**字面量 IN 列表**传进计数 SQL：
// 把这段查询写成子查询塞进 IN/NOT IN 时，优化器不会把它物化一次——实测它会按
// 外层行反复求值（100k 行 model_tags × 20k 行 models），分面从 148 ms 涨到 212 ms。
// 字面量列表让两段都走索引（groups 主键 / idx_models_group_version），代价可预测。
// 每请求算一次（各分面共用），不是每个分面一次。
func (r *modelRepo) hiddenGroupKeys(ctx context.Context, vis domain.VisibilityFilter) ([]string, error) {
	clause, args := visibleClause(vis)
	rows, err := r.q.QueryContext(ctx,
		`SELECT DISTINCT m.group_id`+visibleFrom+`
		  WHERE m.group_id IS NOT NULL AND NOT (`+clause+`)
		  LIMIT ?`, append(args, hiddenGroupCap+1)...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: read hidden group keys: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0, 8)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("mariadb: scan hidden group key: %w", err)
		}
		out = append(out, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate hidden group keys: %w", err)
	}
	return out, nil
}

// facetAggregateSQL 返回「按 tag_id 聚合组数」的一小段 SQL（外层再加排名/截断/联想前缀）。
//
// indexUsable 表示这次请求能不能用组标签索引（= 列表会收敛，且没有版本级筛选）；
// hidden 是含不可见成员的组键（见 hiddenGroupKeys，空表示不需要修正）。
//
// 四种形状（口径相同，只是"怎么得到组数"不同）：
//
//  1. 索引路径（indexUsable 且 hidden 为空，最常见）：收敛后的组键集合 ⋈ 索引，COUNT(*)。
//     正常库（没有"组内部分版本不可见"）全部走这条，这是恢复到改前性能的那条路径。
//
//  2. 索引 + 修正（indexUsable 且 hidden 非空）：两段 UNION ALL——
//     (a) 可见组里**不在** H 的：索引可信，COUNT(*)；
//     (b) 可见组里**在** H 的：逐版本精确（可见版本 ⋈ model_tags，按组键去重）。
//     为什么不能只用 (a)：不可见版本上的标签会进徽标（违反"不可见 = 不存在"，
//     且泄露隐藏资产的存在）。为什么不能全用 (b)：那是 round 13-A 的现算成本
//     （20k 模型 / 5k 组整页 +57%）。H 通常很小（基准库约 150 组），两段都很便宜。
//
//  3. 精确路径（indexUsable=false，grouped）：未收敛可见集 ⋈ model_tags，
//     COUNT(DISTINCT 组键)。带关键词/其它分面时只有它是对的：筛选作用在**版本**上，
//     同一组里可能只有部分版本命中，而索引只知"整组持有"。
//
//  4. 逐行路径（空组库 / grouped=false）：每行自成一组，COUNT(*) 行数就是组数。
//
// 参数按 SQL 文本里占位符出现的顺序收集（调用方直接 append 后续的排名/前缀参数）。
func facetAggregateSQL(vis domain.VisibilityFilter, spec domain.SearchSpec, skip *domain.TagType, types []domain.TagType, indexUsable bool, hidden []string) (string, []any) {
	// typeClause 生成类型限定（只在"部分类型"时需要；全类型时省掉这次 semi-join）。
	// 两段 UNION 时每段各出现一次，所以参数也要各带一份。
	typeClause := func(column string) (string, []any) {
		// 空 types = "不限类型"（联想可以只给前缀）；全类型时限定也没有意义。
		if len(types) == 0 || len(types) >= len(domain.FacetTypes) {
			return "", nil
		}
		args := make([]any, 0, len(types))
		for _, typ := range types {
			args = append(args, string(typ))
		}
		return ` AND ` + column + ` IN (SELECT tt.id FROM tags tt WHERE tt.type IN (` +
			placeholders(len(types)) + `))`, args
	}

	grouped := !spec.Ungrouped
	useIndex := grouped && indexUsable && !hasVersionLevelFilters(spec, skip)

	switch {
	case useIndex && len(hidden) == 0:
		set, setArgs := collapsedGroupKeysSQL(vis, spec, skip)
		typ, typeArgs := typeClause(`gt.tag_id`)
		aggregate := `SELECT gt.tag_id AS tid, COUNT(*) AS c
			  FROM ` + set + ` v STRAIGHT_JOIN model_group_tags gt ON gt.group_key = v.gk
			 WHERE 1 = 1` + typ + `
			 GROUP BY gt.tag_id`
		return aggregate, append(append([]any{}, setArgs...), typeArgs...)
	case useIndex:
		set, setArgs := collapsedGroupKeysSQL(vis, spec, skip)
		visibleWhere, visibleArgs := visibleClause(vis)
		indexType, indexTypeArgs := typeClause(`gt.tag_id`)
		exactType, exactTypeArgs := typeClause(`mt.tag_id`)
		hiddenArgs := make([]any, 0, len(hidden))
		for _, key := range hidden {
			hiddenArgs = append(hiddenArgs, key)
		}
		aggregate := `SELECT u.tid AS tid, SUM(u.c) AS c FROM (
			SELECT gt.tag_id AS tid, COUNT(*) AS c
			  FROM ` + set + ` v STRAIGHT_JOIN model_group_tags gt ON gt.group_key = v.gk
			 WHERE v.gk NOT IN (` + placeholders(len(hidden)) + `)` + indexType + `
			 GROUP BY gt.tag_id
			UNION ALL
			SELECT mt.tag_id AS tid, COUNT(DISTINCT ` + groupKeyExpr + `) AS c
			  FROM model_tags mt
			  JOIN models m ON m.id = mt.model_id
			  JOIN sources s ON s.id = m.source_id
			 WHERE ` + visibleWhere + ` AND m.group_id IN (` + placeholders(len(hidden)) + `)` + exactType + `
			 GROUP BY mt.tag_id
		) u GROUP BY u.tid`
		args := make([]any, 0, len(setArgs)+2*len(hiddenArgs)+len(indexTypeArgs)+len(exactTypeArgs)+len(visibleArgs))
		args = append(args, setArgs...)
		args = append(args, hiddenArgs...)
		args = append(args, indexTypeArgs...)
		args = append(args, visibleArgs...)
		args = append(args, hiddenArgs...)
		args = append(args, exactTypeArgs...)
		return aggregate, args
	case grouped:
		exactSpec := spec
		exactSpec.Ungrouped = true
		set, setArgs := visibleSetSQL(vis, exactSpec, skip, visibleSetOpts{materialize: true})
		typ, typeArgs := typeClause(`mt.tag_id`)
		aggregate := `SELECT mt.tag_id AS tid, COUNT(DISTINCT ` + groupKeyExpr + `) AS c
			  FROM model_tags mt
			  JOIN models m ON m.id = mt.model_id
			  JOIN ` + set + ` v ON v.id = mt.model_id
			 WHERE 1 = 1` + typ + `
			 GROUP BY mt.tag_id`
		return aggregate, append(append([]any{}, setArgs...), typeArgs...)
	default:
		set, setArgs := visibleSetSQL(vis, spec, skip, visibleSetOpts{materialize: true})
		typ, typeArgs := typeClause(`mt.tag_id`)
		aggregate := `SELECT mt.tag_id AS tid, COUNT(*) AS c
			  FROM model_tags mt
			  JOIN ` + set + ` v ON v.id = mt.model_id
			 WHERE 1 = 1` + typ + `
			 GROUP BY mt.tag_id`
		return aggregate, append(append([]any{}, setArgs...), typeArgs...)
	}
}

// facetGroupCounts 用一个分组计算若干分面的计数。
//
// 计数口径（round 13 的裁决；round 13-A2 只换实现、不动语义）：
//
//	分面徽标 = 「加上这个筛选会得到多少个组」
//	         = 可见组（可见集 ∩ 关键词 ∩ 其它分面，按组键收敛后）里持有该标签的组数。
//
// "持有该标签"按**组**判定（组内任一**可见**版本持有即算），所以只挂在非代表版本上的
// 标签也能被数到（round 12 的"只数代表版本"会把它压成 0，而点下去却能筛出 1 个模型）。
//
// 三条计数路径（facetAggregateSQL 里实现，见那里的注释）：
//   - 纯浏览（无关键词/其它分面）+ 组内版本全可见：组标签索引，COUNT(*)；
//   - 纯浏览 + 组内有不可见版本：索引（可信的组）与逐版本精确（有不可见成员的组）之和；
//   - 带版本级筛选：未收敛可见集 ⋈ model_tags，按组键去重（round 13-A 的形状）。
func (r *modelRepo) facetGroupCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, group facetGroup, indexUsable bool, hidden []string) ([]domain.FacetCount, error) {
	aggregate, qargs := facetAggregateSQL(vis, spec, group.skip, group.types, indexUsable, hidden)

	var b strings.Builder
	b.WriteString(`SELECT y.type, y.id, y.name, y.c FROM (
		SELECT t.type AS type, t.id AS id, t.name AS name, g.c AS c,
		       ROW_NUMBER() OVER (PARTITION BY t.type ORDER BY g.c DESC, t.name ASC) AS rn
		  FROM (` + aggregate + `) g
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
	// 与分面同一套 ACL 守卫：含不可见成员的组键（H）用来切分"索引可信"与"逐版本精确"
	// 两段（见 hiddenGroupKeys 与 facetAggregateSQL），每请求算一次。
	hidden, err := r.hiddenGroupKeys(ctx, vis)
	if err != nil {
		return nil, err
	}
	indexUsable := grouped && len(hidden) <= hiddenGroupCap
	if !indexUsable {
		hidden = nil
	}
	return r.suggestVisible(ctx, vis, prefix, types, limit, grouped, indexUsable, hidden)
}

// suggestVisible 是 SuggestVisible 的实现，grouped 决定**计数口径**（候选集不跟着变）。
//
// 口径（round 13 的裁决；round 13-A2 只换实现）：与分面**逐条相同**——计数就是
// 「加上这个筛选会得到多少个组」，所以联想与分面徽标在"无关键词无筛选"时恒等。
//
// 复用 facetAggregateSQL（同一段聚合、同一套路径与 ACL 守卫），只是外层投影不同：
// 分面按类型排名 + 每类型上限，联想按 canonical 前缀过滤 + 计数降序 + 单个上限。
// 为什么必须复用而不是各写一份：两个端点给出同一个标签的两个数字，是 round 12/13
// 反复发作过的病根；共用一段"怎么数组"的 SQL 是最便宜的防复发手段。
func (r *modelRepo) suggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int, grouped, indexUsable bool, hidden []string) ([]domain.TagSuggestion, error) {
	// 前缀归一唯一实现在 internal/textnorm（canonical 本身就是它的产物）：NFKC + casefold
	// + 空白折叠，全角/大小写/中文前缀与两个后端都对齐。
	like := escapeLike(textnorm.Normalize(prefix)) + "%"

	// typeClause 只对"部分类型"限定（空 types = 不限类型）。索引路径的两段各出现一次，
	// 所以参数也要各带一份（占位符在文本里各出现一次）。
	typeClause := func(column string) (string, []any) {
		if len(types) == 0 || len(types) >= len(domain.FacetTypes) {
			return "", nil
		}
		args := make([]any, 0, len(types))
		for _, typ := range types {
			args = append(args, string(typ))
		}
		return ` AND ` + column + ` IN (SELECT tt.id FROM tags tt WHERE tt.type IN (` +
			placeholders(len(types)) + `))`, args
	}

	var (
		query string
		args  []any
	)
	if !indexUsable {
		// 精确路径（空组库 / grouped=false / H 超过上限）：复用 facetAggregateSQL 的
		// 精确与逐行形状，前缀在外层过滤。这条路径不追求前缀驱动——它只服务罕见形态。
		spec := domain.SearchSpec{Ungrouped: !grouped}
		aggregate, qargs := facetAggregateSQL(vis, spec, nil, types, false, nil)
		query = `SELECT STRAIGHT_JOIN t.id, t.type, t.name, u.c AS c
		          FROM (` + aggregate + `) u
		          JOIN tags t ON t.id = u.tid
		          WHERE t.canonical LIKE ? ESCAPE '\\'
		          ORDER BY u.c DESC, t.name ASC LIMIT ?`
		args = append(args, qargs...)
		args = append(args, like, normalizeLimit(limit))
	} else {
		// 索引路径：**前缀驱动**。顺序固定为
		//   tags（canonical 前缀） → model_group_tags（idx_group_tags_tag(tag_id)）
		//   → 可见组集合探测（IN 子查询，物化一次）。
		// 为什么顺序不能反：反过来（从组集合出发）会把整库的 (组, 标签) 行扫一遍，
		// 前缀就失去了把候选缩到 1~2 个标签的能力（20k/5k 组实测 135 ms vs 前缀驱动 ~30 ms）。
		// STRAIGHT_JOIN 钉住 tags 先、model_group_tags 后（后者按 idx_group_tags_tag 取）。
		//
		// ACL 修正：H（含不可见版本的组键）里的组不能直接用索引行计数。这里只对
		// **前缀命中之后**的组补一段逐版本精确（第二段 UNION ALL），H 为空时整段省略；
		// 不为每条联想做一次全库 H 扫描以外的额外工作（H 由调用方每请求算一次）。
		set, setArgs := collapsedGroupKeysSQL(vis, domain.SearchSpec{}, nil)
		visibleWhere, visibleArgs := visibleClause(vis)
		indexType, indexTypeArgs := typeClause(`t1.type`)
		exactType, exactTypeArgs := typeClause(`t2.type`)
		hiddenArgs := make([]any, 0, len(hidden))
		for _, key := range hidden {
			hiddenArgs = append(hiddenArgs, key)
		}

		var b strings.Builder
		b.WriteString(`SELECT STRAIGHT_JOIN t.id, t.type, t.name, SUM(u.c) AS c FROM (
			SELECT gt.tag_id AS tid, COUNT(*) AS c
			  FROM tags t1 STRAIGHT_JOIN model_group_tags gt ON gt.tag_id = t1.id
			 WHERE t1.canonical LIKE ? ESCAPE '\\'` + indexType + `
			   AND gt.group_key IN (SELECT v.gk FROM ` + set + ` v)`)
		if len(hidden) > 0 {
			b.WriteString(`
			   AND gt.group_key NOT IN (` + placeholders(len(hidden)) + `)`)
		}
		b.WriteString(`
			 GROUP BY gt.tag_id`)
		if len(hidden) > 0 {
			b.WriteString(`
			UNION ALL
			SELECT mt.tag_id AS tid, COUNT(DISTINCT ` + groupKeyExpr + `) AS c
			  FROM tags t2
			  JOIN model_tags mt ON mt.tag_id = t2.id
			  JOIN models m ON m.id = mt.model_id
			  JOIN sources s ON s.id = m.source_id
			 WHERE t2.canonical LIKE ? ESCAPE '\\'` + exactType + `
			   AND ` + visibleWhere + ` AND m.group_id IN (` + placeholders(len(hidden)) + `)
			 GROUP BY mt.tag_id`)
		}
		b.WriteString(`
		) u
		  JOIN tags t ON t.id = u.tid
		 GROUP BY t.id, t.type, t.name ORDER BY c DESC, t.name ASC LIMIT ?`)

		args = append(args, like)
		args = append(args, indexTypeArgs...)
		args = append(args, setArgs...)
		args = append(args, hiddenArgs...)
		if len(hidden) > 0 {
			args = append(args, like)
			args = append(args, exactTypeArgs...)
			args = append(args, visibleArgs...)
			args = append(args, hiddenArgs...)
		}
		args = append(args, normalizeLimit(limit))
		query = b.String()
	}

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

// hasVersionLevelFilters 报告"这次分面计数是否带版本级筛选"（关键词或其它分面）。
//
// 为什么这决定能不能用索引：索引的组标签集是**整组**的标签并集，而关键词/其它分面
// 是在**版本**上生效的。若同一组里只有部分版本命中关键词，而标签挂在没命中的版本上，
// 索引会把这一组算进去，但点下去筛不出任何行（徽标 > 结果）。
// 所以带版本级筛选时退回精确路径；无筛选（纯浏览）时"组内所有版本同进同出"，
// 索引与逐版本统计等价。skip 是这个分面自己要忽略的类型（不算"其它分面"）。
func hasVersionLevelFilters(spec domain.SearchSpec, skip *domain.TagType) bool {
	if len(spec.PrefixTerms) > 0 || len(spec.CJKLiterals) > 0 {
		return true
	}
	for _, typ := range domain.FacetTypes {
		if skip != nil && *skip == typ {
			continue
		}
		if len(spec.Filters.ForType(typ)) > 0 {
			return true
		}
	}
	return false
}
