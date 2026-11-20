package mariadb

import (
	"context"
	"fmt"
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

// SearchVisible 返回当前可见集合内的一页结果，并计算分面。
//
// 语义（设计稿 §4.1；与 sqlite 版逐条一致）：
//   - 关键词 = 词元表前缀匹配（PrefixTerms）+ 字面二元组包含（CJKLiterals），两组之间 AND。
//   - 分面筛选：同一类型多选为 OR，类型之间为 AND。
//   - 分面计数忽略自身分面的筛选，保留关键词与其他分面，且只统计可见集合。
//   - 排序固定 updated_at DESC, model_id ASC；返回 Limit+1 条供调用方判页
//     （NextCursor 由 search 包的游标编解码器生成，持久层不持有该逻辑）。
func (r *modelRepo) SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	limit := normalizeLimit(spec.Limit)
	where, args := searchWhere(vis, spec, nil)

	query := `SELECT ` + modelColumns + `, COALESCE(pr.capabilities, '{}')` + visibleFrom + `
		LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id
		WHERE ` + where
	itemArgs := append([]any{}, args...)
	if spec.After != nil {
		query += ` AND (m.updated_at < ? OR (m.updated_at = ? AND m.id > ?))`
		itemArgs = append(itemArgs, spec.After.UpdatedAtMicro, spec.After.UpdatedAtMicro, string(spec.After.ModelID))
	}
	query += ` ORDER BY m.updated_at DESC, m.id ASC LIMIT ?`
	itemArgs = append(itemArgs, limit+1)

	rows, err := r.q.QueryContext(ctx, query, itemArgs...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: search models: %w", err)
	}

	type row struct {
		model domain.Model
		caps  string
	}
	collected := make([]row, 0, limit+1)
	for rows.Next() {
		var (
			m                domain.Model
			created, updated int64
			caps             string
		)
		if err := rows.Scan(&m.ID, &m.SourceID, &m.DisplayName, &m.SearchKey, &m.State,
			&m.PublishedRevisionID, &m.CandidateRevisionID, &m.RowVersion,
			&created, &updated, &caps); err != nil {
			rows.Close()
			return nil, fmt.Errorf("mariadb: scan search row: %w", err)
		}
		m.CreatedAt = fromMicro(created)
		m.UpdatedAt = fromMicro(updated)
		collected = append(collected, row{model: m, caps: caps})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("mariadb: iterate search rows: %w", err)
	}
	rows.Close()

	ids := make([]domain.ModelID, len(collected))
	for i, c := range collected {
		ids[i] = c.model.ID
	}
	tags, err := r.tagsForModels(ctx, ids)
	if err != nil {
		return nil, err
	}

	items := make([]domain.ModelSummary, 0, len(collected))
	for _, c := range collected {
		caps := decodeCapability(c.caps)
		summary := domain.ModelSummary{
			ID:          c.model.ID,
			DisplayName: c.model.DisplayName,
			State:       c.model.State,
			RowVersion:  c.model.RowVersion,
			UpdatedAt:   c.model.UpdatedAt,
			Tags:        tags[c.model.ID],
			Capability:  caps,
		}
		if c.model.PublishedRevisionID == "" || caps.Static == domain.CapabilityUnavailable {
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
func (r *modelRepo) countVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (int, error) {
	where, args := searchWhere(vis, spec, nil)
	var n int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*)`+visibleFrom+` WHERE `+where, args...).Scan(&n); err != nil {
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
// SQL 形状（三处都是为了把「每个关联一行」变成「每个标签一行」）：
//  1. 可见集写成**派生表 v 并 JOIN**，而不是 `mt.model_id IN (子查询)`。
//     这是整条查询快慢的分水岭：IN 子查询会被逐行重算（实测 'mik' 前缀的分面
//     查询扫描 5,369,234 行 / 985 ms），派生表只物化一次（13 ms）。
//  2. 最内层只 GROUP BY mt.tag_id，不 JOIN tags —— 避免为每个关联行回查一次 tags；
//     聚合结果（几百行）再 JOIN tags 补 type/name。
//  3. 用 ROW_NUMBER() 按类型排名并截断到 facetLimit，保持「每类型最多 200 条、
//     按 COUNT 降序、同数按 name 升序」的原语义。
//
// 计数用 COUNT(*) 而不是 COUNT(DISTINCT mt.model_id)：model_tags 的主键是
// (model_id, tag_id)，同一 tag_id 下 model_id 天然唯一，两者等价而前者省掉去重开销。
func (r *modelRepo) facetGroupCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, group facetGroup) ([]domain.FacetCount, error) {
	where, args := searchWhere(vis, spec, group.skip)

	// 占位符顺序 = 派生表里的可见集条件 → 类型限定 → 每类型条数上限。
	qargs := make([]any, 0, len(args)+len(group.types)+1)
	qargs = append(qargs, args...)

	var b strings.Builder
	b.WriteString(`SELECT y.type, y.id, y.name, y.c FROM (
		SELECT t.type AS type, t.id AS id, t.name AS name, g.c AS c,
		       ROW_NUMBER() OVER (PARTITION BY t.type ORDER BY g.c DESC, t.name ASC) AS rn
		  FROM (SELECT mt.tag_id AS tid, COUNT(*) AS c
		          FROM model_tags mt
		          JOIN (SELECT m.id` + visibleFrom + ` WHERE ` + where + ` ` + materializeHint + `) v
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
// 形状与 facets 同理（见 facetGroupCounts）：可见集作为派生表 JOIN 进来，并把
// 连接顺序固定为 tags → model_tags → 可见集（STRAIGHT_JOIN）。
//
// 为什么必须固定顺序：tags 上的前缀过滤通常只剩 1~2 个标签，先按 tag_id 取到这些
// 标签的关联行（远小于全表），再逐行探测可见集；反过来让优化器自由选择时，它会
// 从 model_tags 全表（250,000 行）出发、对每行探测可见集，实测 340 ms → 10 ms。
//
// `COUNT(*)` 与原来的 `COUNT(DISTINCT mt.model_id)` 等价：结果按 t.id 分组，
// 而 (model_id, tag_id) 是 model_tags 的主键，同一标签下 model_id 不会重复。
func (r *modelRepo) SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	visClause, visArgs := visibleClause(vis)

	query := `SELECT STRAIGHT_JOIN t.id, t.type, t.name, COUNT(*) AS c
	          FROM tags t
	          JOIN model_tags mt ON mt.tag_id = t.id
	          JOIN (SELECT m.id` + visibleFrom + ` WHERE ` + visClause + `) v
	            ON v.id = mt.model_id
	          WHERE t.canonical LIKE ? ESCAPE '\\'`
	// 参数顺序必须与 SQL 文本里的占位符顺序一致：派生表的可见性条件在 JOIN 里，
	// 先于 WHERE 的 canonical 前缀出现。
	args := make([]any, 0, len(visArgs)+1+len(types)+1)
	args = append(args, visArgs...)
	// 归一唯一实现在 internal/textnorm（sqlite 版用的是 strings.ToLower：ASCII 结果相同，
	// 非 ASCII 时这里更正确——canonical 本身就是 textnorm.Normalize 的产物）。
	args = append(args, escapeLike(textnorm.Normalize(prefix))+"%")
	if len(types) > 0 {
		query += ` AND t.type IN (` + placeholders(len(types)) + `)`
		for _, t := range types {
			args = append(args, string(t))
		}
	}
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
