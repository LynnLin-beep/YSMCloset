package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// modelRepo 覆盖目录、检索与分面。可见性 SQL 只经 visibility.go 组装。
type modelRepo struct{ q querier }

// previewUnavailableReason 是详情/列表里"可读但无预览"的稳定原因码（设计稿 §7.2）。
const previewUnavailableReason = "PREVIEW_UNAVAILABLE"

const modelColumns = `m.id, m.source_id, m.display_name, m.search_key, m.state,
	COALESCE(m.published_revision_id, ''), COALESCE(m.candidate_revision_id, ''),
	m.row_version, m.created_at, m.updated_at`

func scanModel(s scanner) (domain.Model, error) {
	var (
		m                domain.Model
		created, updated int64
	)
	if err := s.Scan(&m.ID, &m.SourceID, &m.DisplayName, &m.SearchKey, &m.State,
		&m.PublishedRevisionID, &m.CandidateRevisionID, &m.RowVersion, &created, &updated); err != nil {
		return domain.Model{}, err
	}
	m.CreatedAt = fromMicro(created)
	m.UpdatedAt = fromMicro(updated)
	return m, nil
}

// nullableID 把空 ID 写成 NULL（外键列不接受空串）。
func nullableID[T ~string](id T) any {
	if id == "" {
		return nil
	}
	return string(id)
}

// Get 按 ID 取模型（不做可见性判定；调用方必须自行授权）。
func (r *modelRepo) Get(ctx context.Context, id domain.ModelID) (*domain.Model, error) {
	m, err := scanModel(r.q.QueryRowContext(ctx, `SELECT `+modelColumns+` FROM models m WHERE m.id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model by id: %w", err)
	}
	return &m, nil
}

// Create 建立模型；同一 source 已有模型时返回 created=false（不修改既有行）。
//
// 契约缺口：端口只返回 bool，不返回既有模型 ID。同一来源重复登记时调用方无法
// 从返回值拿到模型 ID，只能判定"已存在"。见交付说明中的缺口清单。
func (r *modelRepo) Create(ctx context.Context, m domain.Model) (bool, error) {
	if m.ID == "" {
		return false, fmt.Errorf("sqlite: model id is required")
	}
	if !validModelState(m.State) {
		return false, domain.NewValidation(domain.FieldError{Field: "state", Reason: "unknown model state"})
	}
	rowVersion := m.RowVersion
	if rowVersion <= 0 {
		rowVersion = 1
	}
	res, err := r.q.ExecContext(ctx,
		`INSERT INTO models (id, source_id, display_name, search_key, state,
		                     published_revision_id, candidate_revision_id, row_version, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (source_id) DO NOTHING`,
		m.ID, m.SourceID, m.DisplayName, m.SearchKey, string(m.State),
		nullableID(m.PublishedRevisionID), nullableID(m.CandidateRevisionID),
		rowVersion, micro(m.CreatedAt), micro(m.UpdatedAt))
	if err != nil {
		return false, fmt.Errorf("sqlite: create model %s: %w", m.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: create model %s: %w", m.ID, err)
	}
	return n > 0, nil
}

// PatchMetadata 更新显示名与普通标签，返回新 row_version。
//
// 版本判定与写入在同一事务内：期望版本不符返回 domain.ErrPreconditionFailed（对外 412）。
// 受控标签（受限标签 / 年龄分级）是否可改由 catalog 用例判定——审核批准需要写入
// 年龄分级，这条路径同样经过本方法，所以这里不做策略判定（见交付说明）。
func (r *modelRepo) PatchMetadata(ctx context.Context, id domain.ModelID, expected int64, patch domain.MetadataPatch, now time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET row_version = row_version + 1, updated_at = ? WHERE id = ? AND row_version = ?`,
		micro(now), id, expected)
	if err != nil {
		return 0, fmt.Errorf("sqlite: patch model %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: patch model %s: %w", id, err)
	}
	if affected == 0 {
		return 0, r.classifyModelWrite(ctx, id)
	}

	if patch.DisplayName != nil {
		if _, err := r.q.ExecContext(ctx,
			`UPDATE models SET display_name = ? WHERE id = ?`, *patch.DisplayName, id); err != nil {
			return 0, fmt.Errorf("sqlite: patch display name: %w", err)
		}
	}
	for _, tagID := range patch.AddTags {
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO model_tags (model_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			id, tagID); err != nil {
			return 0, fmt.Errorf("sqlite: patch add tag %s: %w", tagID, err)
		}
	}
	for _, tagID := range patch.RemoveTags {
		if _, err := r.q.ExecContext(ctx,
			`DELETE FROM model_tags WHERE model_id = ? AND tag_id = ?`, id, tagID); err != nil {
			return 0, fmt.Errorf("sqlite: patch remove tag %s: %w", tagID, err)
		}
	}
	// 目录变更（显示名或标签）会让旧游标失效：与写入同事务递增 catalog_epoch。
	if err := bumpEpoch(ctx, r.q, keyCatalogEpoch); err != nil {
		return 0, err
	}
	return r.modelRowVersion(ctx, id)
}

// classifyModelWrite 区分"模型不存在"与"版本冲突"：先 404 后 412。
func (r *modelRepo) classifyModelWrite(ctx context.Context, id domain.ModelID) error {
	var n int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM models WHERE id = ?`, id).Scan(&n); err != nil {
		return fmt.Errorf("sqlite: classify model write: %w", err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return domain.ErrPreconditionFailed
}

func (r *modelRepo) modelRowVersion(ctx context.Context, id domain.ModelID) (int64, error) {
	var v int64
	if err := r.q.QueryRowContext(ctx, `SELECT row_version FROM models WHERE id = ?`, id).Scan(&v); err != nil {
		if errNotFound(err) {
			return 0, domain.ErrNotFound
		}
		return 0, fmt.Errorf("sqlite: model row_version: %w", err)
	}
	return v, nil
}

// UpdateSearchKey 重算检索键（NFKC + casefold + 空白归一的产物由 internal/search 提供）。
//
// models_fts 由 migrations/0002 的触发器同步，这里不需要额外维护。
func (r *modelRepo) UpdateSearchKey(ctx context.Context, id domain.ModelID, searchKey string) error {
	res, err := r.q.ExecContext(ctx, `UPDATE models SET search_key = ? WHERE id = ?`, searchKey, id)
	if err != nil {
		return fmt.Errorf("sqlite: update search key: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	// 检索键变化会改变关键词命中集合，同样递增目录代次。
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

// SetState 更新状态与已发布/候选版本指针。
//
// row_version 与 catalog_epoch 在同一事务内递增：状态变化改变可见集合，
// 旧游标必须失效（设计稿 §4.1 稳定排序 + 代次）。
func (r *modelRepo) SetState(ctx context.Context, id domain.ModelID, state domain.ModelState, published, candidate *domain.RevisionID, now time.Time) error {
	if !validModelState(state) {
		return domain.NewValidation(domain.FieldError{Field: "state", Reason: "unknown model state"})
	}
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET state = ?, published_revision_id = ?, candidate_revision_id = ?,
		                   row_version = row_version + 1, updated_at = ?
		 WHERE id = ?`,
		string(state), nullableIDPtr(published), nullableIDPtr(candidate), micro(now), id)
	if err != nil {
		return fmt.Errorf("sqlite: set model state %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

// nullableIDPtr 把 *RevisionID 写成 NULL/字符串。
func nullableIDPtr(id *domain.RevisionID) any {
	if id == nil || *id == "" {
		return nil
	}
	return string(*id)
}

// TagsForModel 返回模型的标签（按类型、规范名排序），不做可见性判定。
func (r *modelRepo) TagsForModel(ctx context.Context, id domain.ModelID) ([]domain.Tag, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT t.id, t.type, t.name, t.canonical
		 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		 WHERE mt.model_id = ?
		 ORDER BY t.type ASC, t.canonical ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("sqlite: tags for model: %w", err)
	}
	return collectTags(rows)
}

// CountVisibleWithTag 统计可见集合内引用某标签的模型数（策略影响面展示用）。
func (r *modelRepo) CountVisibleWithTag(ctx context.Context, vis domain.VisibilityFilter, tagID domain.TagID) (int, error) {
	clause, args := visibleClause(vis)
	args = append(args, string(tagID))
	var n int
	err := r.q.QueryRowContext(ctx,
		`SELECT COUNT(*)`+visibleFrom+`
		 JOIN model_tags cmt ON cmt.model_id = m.id
		 WHERE `+clause+` AND cmt.tag_id = ?`, args...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("sqlite: count visible with tag: %w", err)
	}
	return n, nil
}

// Detail 返回当前可见的模型详情；不可见与不存在统一 domain.ErrNotFound。
func (r *modelRepo) Detail(ctx context.Context, vis domain.VisibilityFilter, id domain.ModelID) (*domain.ModelDetail, error) {
	clause, args := visibleClause(vis)
	args = append(args, string(id))

	var (
		m                domain.Model
		sourceStatus     domain.SourceStatus
		created, updated int64
	)
	err := r.q.QueryRowContext(ctx,
		`SELECT `+modelColumns+`, s.status`+visibleFrom+` WHERE `+clause+` AND m.id = ?`, args...).
		Scan(&m.ID, &m.SourceID, &m.DisplayName, &m.SearchKey, &m.State,
			&m.PublishedRevisionID, &m.CandidateRevisionID, &m.RowVersion,
			&created, &updated, &sourceStatus)
	if err != nil {
		if errNotFound(err) {
			// 不存在与不可见对外一致（设计稿 §4.2 防泄漏）。
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model detail: %w", err)
	}
	m.CreatedAt = fromMicro(created)
	m.UpdatedAt = fromMicro(updated)

	tags, err := r.TagsForModel(ctx, id)
	if err != nil {
		return nil, err
	}

	detail := &domain.ModelDetail{
		ModelSummary: domain.ModelSummary{
			ID:          m.ID,
			DisplayName: m.DisplayName,
			State:       m.State,
			RowVersion:  m.RowVersion,
			UpdatedAt:   m.UpdatedAt,
			Tags:        tags,
		},
		SourceID:     m.SourceID,
		SourceStatus: sourceStatus,
	}

	if m.PublishedRevisionID != "" {
		summary, err := loadRevisionSummary(ctx, r.q, m.PublishedRevisionID)
		if err != nil {
			return nil, err
		}
		detail.Published = &summary
		detail.Capability = summary.Capability
		detail.FormatFamily = summary.FormatFamily
		detail.FormatVersion = summary.FormatVersion
		detail.Diagnostics = summary.Diagnostics
	}
	if m.CandidateRevisionID != "" && m.CandidateRevisionID != m.PublishedRevisionID {
		summary, err := loadRevisionSummary(ctx, r.q, m.CandidateRevisionID)
		if err != nil {
			return nil, err
		}
		detail.Candidate = &summary
	}
	if detail.Published == nil || detail.Capability.Static == domain.CapabilityUnavailable {
		detail.PreviewUnavailableReason = previewUnavailableReason
	}
	return detail, nil
}

// ListPending 返回待审队列。
//
// 脱敏口径（设计稿 §4.2）：待审资产不在公开可见集合内，管理员只有在满足该模型
// 全部受限标签的组要求时才可看到元数据；否则只返回不透明 revision/model ID 与状态。
// 因此这里用的是"受限标签谓词"，而不是完整的 visibleClause。
func (r *modelRepo) ListPending(ctx context.Context, vis domain.VisibilityFilter, after *domain.CursorPosition, limit int) ([]domain.ReviewItem, error) {
	tagOK, args := restrictedClause(vis)

	query := `SELECT m.id, m.state, COALESCE(m.candidate_revision_id, ''), m.display_name, m.updated_at,
	                 COALESCE(r.created_at, m.updated_at),
	                 COALESCE(r.format_family, ''), COALESCE(r.capabilities, '{}'), COALESCE(r.diagnostics, '[]'),
	                 (` + tagOK + `) AS tag_ok
	          ` + visibleFrom + `
	          LEFT JOIN model_revisions r ON r.id = m.candidate_revision_id
	          WHERE m.state = ?`
	args = append(args, string(domain.ModelPendingReview))

	if after != nil {
		query += ` AND (m.updated_at < ? OR (m.updated_at = ? AND m.id > ?))`
		args = append(args, after.UpdatedAtMicro, after.UpdatedAtMicro, string(after.ModelID))
	}
	query += ` ORDER BY m.updated_at DESC, m.id ASC LIMIT ?`
	args = append(args, normalizeLimit(limit))

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list pending reviews: %w", err)
	}
	defer rows.Close()

	out := []domain.ReviewItem{}
	for rows.Next() {
		var (
			item                domain.ReviewItem
			candidate           string
			displayName         string
			updated, submitted  int64
			family, caps, diags string
			tagOKFlag           int
		)
		if err := rows.Scan(&item.ModelID, &item.State, &candidate, &displayName, &updated, &submitted,
			&family, &caps, &diags, &tagOKFlag); err != nil {
			return nil, fmt.Errorf("sqlite: scan review item: %w", err)
		}
		item.RevisionID = domain.RevisionID(candidate)
		item.SubmittedAt = fromMicro(submitted)
		if tagOKFlag != 0 {
			item.DisplayName = displayName
			item.FormatFamily = family
			item.Capability = decodeCapability(caps)
			item.Diagnostics = decodeDiagnostics(diags)
			item.Redacted = false
		} else {
			// 脱敏：不返回名称、格式、能力与诊断，避免借管理面枚举隐藏资产。
			item.DisplayName = ""
			item.FormatFamily = ""
			item.Capability = domain.CapabilitySet{}
			item.Diagnostics = nil
			item.Redacted = true
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate review items: %w", err)
	}
	return out, nil
}

// tagCounts 是分面/联想共用的计数辅助：把标签类型过滤后的计数结果转成 domain.FacetCount。
func (r *modelRepo) tagCounts(ctx context.Context, query string, args []any, limit int) ([]domain.FacetCount, error) {
	args = append(args, normalizeLimit(limit))
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: tag counts: %w", err)
	}
	defer rows.Close()
	out := []domain.FacetCount{}
	for rows.Next() {
		var (
			c domain.FacetCount
			n int
		)
		if err := rows.Scan(&c.TagID, &c.Type, &c.Name, &n); err != nil {
			return nil, fmt.Errorf("sqlite: scan tag count: %w", err)
		}
		c.Count = n
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate tag counts: %w", err)
	}
	return out, nil
}

// validModelState 报告模型状态是否为已知值（domain 侧未提供该方法）。
func validModelState(s domain.ModelState) bool {
	switch s {
	case domain.ModelPendingReview, domain.ModelPublished, domain.ModelRejected, domain.ModelUnavailable:
		return true
	}
	return false
}

// BySource 按来源查找模型。扫描/ingest 需要「同来源已登记则复用原模型 ID」，
// 而 Create 的 ON CONFLICT DO NOTHING 不返回既有行，故单独提供。
func (r *modelRepo) BySource(ctx context.Context, sourceID domain.SourceID) (*domain.Model, error) {
	m, err := scanModel(r.q.QueryRowContext(ctx, `SELECT `+modelColumns+` FROM models m WHERE m.source_id = ?`, sourceID))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model by source: %w", err)
	}
	return &m, nil
}
