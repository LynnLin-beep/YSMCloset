package mariadb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// revisionRepo 是版本记录与发布指针。
type revisionRepo struct{ q querier }

const revisionSummaryColumns = `r.id, r.model_id, r.generation, r.format_family, r.format_version,
	r.version_bucket, r.capabilities, r.diagnostics, r.created_at`

const revisionColumns = revisionSummaryColumns + `, r.input_digest, r.probe_evidence, r.ir_digest, r.published_at`

// revisionInsertColumns 是 INSERT 用的列名（不带表别名）。
const revisionInsertColumns = `id, model_id, generation, format_family, format_version,
	version_bucket, capabilities, diagnostics, created_at, input_digest, probe_evidence, ir_digest, published_at`

// scanRevisionSummary 读取版本公开摘要（能力与诊断以 JSON 文本存库）。
func scanRevisionSummary(s scanner) (domain.RevisionSummary, error) {
	var (
		rs           domain.RevisionSummary
		caps, diags  string
		createdMicro int64
	)
	if err := s.Scan(&rs.ID, &rs.ModelID, &rs.Generation, &rs.FormatFamily, &rs.FormatVersion,
		&rs.VersionBucket, &caps, &diags, &createdMicro); err != nil {
		return domain.RevisionSummary{}, err
	}
	rs.Capability = decodeCapability(caps)
	rs.Diagnostics = decodeDiagnostics(diags)
	rs.CreatedAt = fromMicro(createdMicro)
	return rs, nil
}

// scanRevision 读取完整版本记录。
func scanRevision(s scanner) (*domain.ModelRevision, error) {
	var (
		rev            domain.ModelRevision
		caps, diags    string
		createdMicro   int64
		publishedMicro sql.NullInt64
	)
	if err := s.Scan(&rev.ID, &rev.ModelID, &rev.Generation, &rev.FormatFamily, &rev.FormatVersion,
		&rev.VersionBucket, &caps, &diags, &createdMicro,
		&rev.InputDigest, &rev.ProbeEvidence, &rev.IREDigest, &publishedMicro); err != nil {
		return nil, err
	}
	rev.Capability = decodeCapability(caps)
	rev.Diagnostics = decodeDiagnostics(diags)
	rev.CreatedAt = fromMicro(createdMicro)
	rev.PublishedAt = timeFromNull(publishedMicro)
	return &rev, nil
}

// decodeCapability 解析能力 JSON；坏数据按"全部不可用"处理，绝不放宽。
func decodeCapability(raw string) domain.CapabilitySet {
	if raw == "" || raw == "{}" {
		return domain.CapabilitySet{}
	}
	var c domain.CapabilitySet
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return domain.CapabilitySet{}
	}
	return c
}

// decodeDiagnostics 解析诊断 JSON。
func decodeDiagnostics(raw string) []domain.Diagnostic {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var d []domain.Diagnostic
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil
	}
	if len(d) == 0 {
		return nil
	}
	return d
}

// encodeCapability 序列化能力集合。
func encodeCapability(c domain.CapabilitySet) string {
	b, err := json.Marshal(c)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// encodeDiagnostics 序列化诊断；nil 存为 []。
func encodeDiagnostics(d []domain.Diagnostic) string {
	if len(d) == 0 {
		return "[]"
	}
	b, err := json.Marshal(d)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// loadRevisionSummary 读取版本摘要（供详情视图使用）。
func loadRevisionSummary(ctx context.Context, q querier, id domain.RevisionID) (domain.RevisionSummary, error) {
	rs, err := scanRevisionSummary(q.QueryRowContext(ctx,
		`SELECT `+revisionSummaryColumns+` FROM model_revisions r WHERE r.id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return domain.RevisionSummary{}, domain.ErrNotFound
		}
		return domain.RevisionSummary{}, fmt.Errorf("mariadb: revision summary: %w", err)
	}
	return rs, nil
}

// Get 按 ID 取版本。
func (r *revisionRepo) Get(ctx context.Context, id domain.RevisionID) (*domain.ModelRevision, error) {
	rev, err := scanRevision(r.q.QueryRowContext(ctx,
		`SELECT `+revisionColumns+` FROM model_revisions r WHERE r.id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: revision by id: %w", err)
	}
	return rev, nil
}

// Create 登记解析结果版本。
func (r *revisionRepo) Create(ctx context.Context, rev domain.ModelRevision) error {
	if rev.ID == "" {
		return fmt.Errorf("mariadb: revision id is required")
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO model_revisions (`+revisionInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rev.ID, rev.ModelID, rev.Generation, rev.FormatFamily, rev.FormatVersion, rev.VersionBucket,
		encodeCapability(rev.Capability), encodeDiagnostics(rev.Diagnostics), micro(rev.CreatedAt),
		rev.InputDigest, rev.ProbeEvidence, rev.IREDigest, microPtr(rev.PublishedAt))
	if err != nil {
		return fmt.Errorf("mariadb: create revision %s: %w", rev.ID, err)
	}
	return nil
}

// ListByModel 返回模型的全部版本（新代次在前）。
func (r *revisionRepo) ListByModel(ctx context.Context, id domain.ModelID) ([]domain.ModelRevision, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+revisionColumns+` FROM model_revisions r WHERE r.model_id = ? ORDER BY r.generation DESC`, id)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list revisions: %w", err)
	}
	defer rows.Close()
	out := []domain.ModelRevision{}
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan revision: %w", err)
		}
		out = append(out, *rev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate revisions: %w", err)
	}
	return out, nil
}

// CandidateForSource 返回某来源的候选版本：优先 models.candidate_revision_id，
// 否则退回该模型的最大代次（首次解析后还没有指针时的情形）。
func (r *revisionRepo) CandidateForSource(ctx context.Context, sourceID domain.SourceID) (*domain.ModelRevision, error) {
	var (
		modelID   domain.ModelID
		candidate string
	)
	if err := r.q.QueryRowContext(ctx,
		`SELECT m.id, COALESCE(m.candidate_revision_id, '') FROM models m WHERE m.source_id = ?`,
		sourceID).Scan(&modelID, &candidate); err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: candidate for source: %w", err)
	}
	if candidate != "" {
		return r.Get(ctx, domain.RevisionID(candidate))
	}
	rev, err := scanRevision(r.q.QueryRowContext(ctx,
		`SELECT `+revisionColumns+` FROM model_revisions r WHERE r.model_id = ? ORDER BY r.generation DESC LIMIT 1`,
		modelID))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: candidate for source: %w", err)
	}
	return rev, nil
}

// Publish 以代次 CAS 发布版本；代次不符返回 domain.ErrPreconditionFailed。
//
// 发布同时设置模型的已发布指针、递增 row_version 与 catalog_epoch，全部在同一事务内。
func (r *revisionRepo) Publish(ctx context.Context, id domain.RevisionID, expectedGeneration int64, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE model_revisions SET published_at = ? WHERE id = ? AND generation = ?`,
		micro(now), id, expectedGeneration)
	if err != nil {
		return fmt.Errorf("mariadb: publish revision: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mariadb: publish revision: %w", err)
	}
	if affected == 0 {
		// 区分"版本不存在"（404）与"代次已变"（412）。
		var n int
		if err := r.q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM model_revisions WHERE id = ?`, id).Scan(&n); err != nil {
			return fmt.Errorf("mariadb: publish revision classify: %w", err)
		}
		if n == 0 {
			return domain.ErrNotFound
		}
		return domain.ErrPreconditionFailed
	}

	var modelID domain.ModelID
	if err := r.q.QueryRowContext(ctx,
		`SELECT model_id FROM model_revisions WHERE id = ?`, id).Scan(&modelID); err != nil {
		return fmt.Errorf("mariadb: publish revision model: %w", err)
	}
	if _, err := r.q.ExecContext(ctx,
		`UPDATE models SET published_revision_id = ?, row_version = row_version + 1, updated_at = ?
		 WHERE id = ?`, string(id), micro(now), modelID); err != nil {
		return fmt.Errorf("mariadb: publish revision model pointer: %w", err)
	}
	// 发布同样改 updated_at（§14.1 第 2 条：时间戳变化会改平局胜负），
	// 因此该行所在组要重算头与计数。组键必须在改完之后仍可读——这里读的是同一行的
	// group_id，UPDATE 没有动它，读一次即可。
	groupID, err := modelGroupID(ctx, r.q, modelID)
	if err != nil {
		return err
	}
	if err := refreshGroupHeads(ctx, r.q, []string{groupID}); err != nil {
		return err
	}
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

// SetCapability 记录能力与诊断（发布前校验产物时调用）。
func (r *revisionRepo) SetCapability(ctx context.Context, id domain.RevisionID, caps domain.CapabilitySet, diagnostics []domain.Diagnostic) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE model_revisions SET capabilities = ?, diagnostics = ? WHERE id = ?`,
		encodeCapability(caps), encodeDiagnostics(diagnostics), id)
	if err != nil {
		return fmt.Errorf("mariadb: set capability: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}
