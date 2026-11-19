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
func (r *modelRepo) facetCounts(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, typ domain.TagType) ([]domain.FacetCount, error) {
	where, args := searchWhere(vis, spec, &typ)
	query := `SELECT t.id, t.type, t.name, COUNT(DISTINCT mt.model_id) AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id
	          WHERE t.type = ?
	            AND mt.model_id IN (SELECT m.id` + visibleFrom + ` WHERE ` + where + `)
	          GROUP BY t.id, t.type, t.name
	          ORDER BY c DESC, t.name ASC
	          LIMIT ?`
	qargs := append([]any{string(typ)}, args...)
	return r.tagCounts(ctx, query, qargs, facetLimit)
}

// SuggestVisible 返回可见集合内的标签联想。
func (r *modelRepo) SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	visClause, visArgs := visibleClause(vis)

	query := `SELECT t.id, t.type, t.name, COUNT(DISTINCT mt.model_id) AS c
	          FROM tags t JOIN model_tags mt ON mt.tag_id = t.id
	          WHERE t.canonical LIKE ? ESCAPE '\\'`
	// 归一唯一实现在 internal/textnorm（sqlite 版用的是 strings.ToLower：ASCII 结果相同，
	// 非 ASCII 时这里更正确——canonical 本身就是 textnorm.Normalize 的产物）。
	args := []any{escapeLike(textnorm.Normalize(prefix)) + "%"}
	if len(types) > 0 {
		query += ` AND t.type IN (` + placeholders(len(types)) + `)`
		for _, t := range types {
			args = append(args, string(t))
		}
	}
	query += ` AND mt.model_id IN (SELECT m.id` + visibleFrom + ` WHERE ` + visClause + `)`
	args = append(args, visArgs...)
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
			`EXISTS (SELECT 1 FROM model_terms kt WHERE kt.model_id = m.id AND kt.term LIKE ? ESCAPE '\\')`)
		args = append(args, escapeLike(term)+"%")
	}
	for _, lit := range spec.CJKLiterals {
		reqs, ok := literalTerms(lit)
		if !ok {
			return "0 = 1", nil
		}
		for _, req := range reqs {
			parts = append(parts,
				`EXISTS (SELECT 1 FROM model_terms kt WHERE kt.model_id = m.id AND kt.term = ?)`)
			args = append(args, req)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "(" + strings.Join(parts, " AND ") + ")", args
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
