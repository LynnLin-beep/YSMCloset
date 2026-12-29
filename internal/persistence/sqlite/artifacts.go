package sqlite

import (
	"context"
	"fmt"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// artifactRepo 登记已发布衍生物；未登记文件不可获取（设计稿 §5.3）。
type artifactRepo struct{ q querier }

const artifactColumns = `id, revision_id, kind, media_type, size_bytes, digest, rel_path, created_at`

func scanArtifact(s scanner) (*domain.PreviewArtifact, error) {
	var (
		a       domain.PreviewArtifact
		created int64
	)
	if err := s.Scan(&a.ID, &a.RevisionID, &a.Kind, &a.MediaType, &a.SizeBytes, &a.Digest, &a.RelPath, &created); err != nil {
		return nil, err
	}
	a.CreatedAt = fromMicro(created)
	return &a, nil
}

// Create 批量登记衍生物（整批原子：任一失败则整批回滚）。
//
// (revision_id, kind, digest) 唯一：重复登记同一产物是幂等的，不报错。
func (r *artifactRepo) Create(ctx context.Context, artifacts []domain.PreviewArtifact) error {
	for _, a := range artifacts {
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO preview_artifacts (`+artifactColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (revision_id, kind, digest) DO NOTHING`,
			a.ID, a.RevisionID, a.Kind, a.MediaType, a.SizeBytes, a.Digest, a.RelPath, micro(a.CreatedAt)); err != nil {
			return fmt.Errorf("sqlite: create artifact %s: %w", a.ID, err)
		}
	}
	return nil
}

// ListByRevision 返回版本的产物清单。
func (r *artifactRepo) ListByRevision(ctx context.Context, id domain.RevisionID) ([]domain.PreviewArtifact, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+artifactColumns+` FROM preview_artifacts WHERE revision_id = ? ORDER BY kind ASC, id ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list artifacts: %w", err)
	}
	defer rows.Close()
	out := []domain.PreviewArtifact{}
	for rows.Next() {
		a, err := scanArtifact(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan artifact: %w", err)
		}
		out = append(out, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate artifacts: %w", err)
	}
	return out, nil
}

// Get 按 ID 取单个产物。
func (r *artifactRepo) Get(ctx context.Context, id domain.ArtifactID) (*domain.PreviewArtifact, error) {
	a, err := scanArtifact(r.q.QueryRowContext(ctx,
		`SELECT `+artifactColumns+` FROM preview_artifacts WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: artifact by id: %w", err)
	}
	return a, nil
}
