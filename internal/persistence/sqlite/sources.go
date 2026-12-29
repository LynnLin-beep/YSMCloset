package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// sourceRepo 是来源登记与对账状态。
type sourceRepo struct{ q querier }

const sourceColumns = `id, root_id, rel_path, file_kind, size_bytes, mtime_ns, content_digest, generation, status, scan_generation, created_at, updated_at`

func scanSource(s scanner) (*domain.Source, error) {
	var (
		src              domain.Source
		created, updated int64
	)
	if err := s.Scan(&src.ID, &src.RootID, &src.RelPath, &src.FileKind, &src.SizeBytes, &src.MTimeNS,
		&src.ContentDigest, &src.Generation, &src.Status, &src.ScanGeneration, &created, &updated); err != nil {
		return nil, err
	}
	src.CreatedAt = fromMicro(created)
	src.UpdatedAt = fromMicro(updated)
	return &src, nil
}

// Get 按 ID 取来源。
func (r *sourceRepo) Get(ctx context.Context, id domain.SourceID) (*domain.Source, error) {
	src, err := scanSource(r.q.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM sources WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: source by id: %w", err)
	}
	return src, nil
}

// ByPath 按 (root_id, rel_path) 取来源。
func (r *sourceRepo) ByPath(ctx context.Context, rootID domain.RootID, relPath string) (*domain.Source, error) {
	src, err := scanSource(r.q.QueryRowContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE root_id = ? AND rel_path = ?`, rootID, relPath))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: source by path: %w", err)
	}
	return src, nil
}

// ListByRoot 返回根下全部来源（对账需要全量集合，按相对路径排序保证稳定）。
func (r *sourceRepo) ListByRoot(ctx context.Context, rootID domain.RootID) ([]domain.Source, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE root_id = ? ORDER BY rel_path ASC`, rootID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list sources: %w", err)
	}
	defer rows.Close()
	out := []domain.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan source: %w", err)
		}
		out = append(out, *src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate sources: %w", err)
	}
	return out, nil
}

// Upsert 按 (root_id, rel_path) 写入并返回持久化后的记录。
//
// 语义：已存在则更新文件身份提示、代次与扫描代次；status 为空时保留既有状态
// （避免把已审核通过的 active 误降级为 pending）。
func (r *sourceRepo) Upsert(ctx context.Context, s domain.Source) (*domain.Source, error) {
	if s.ID == "" {
		return nil, fmt.Errorf("sqlite: source id is required")
	}
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources
		 SET file_kind = ?, size_bytes = ?, mtime_ns = ?, content_digest = ?,
		     generation = ?, status = COALESCE(NULLIF(?, ''), status), scan_generation = ?, updated_at = ?
		 WHERE root_id = ? AND rel_path = ?`,
		string(s.FileKind), s.SizeBytes, s.MTimeNS, s.ContentDigest,
		s.Generation, string(s.Status), s.ScanGeneration, micro(s.UpdatedAt),
		s.RootID, s.RelPath)
	if err != nil {
		return nil, fmt.Errorf("sqlite: upsert source (update): %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("sqlite: upsert source (update): %w", err)
	}
	if affected == 0 {
		status := s.Status
		if status == "" {
			status = domain.SourcePending
		}
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO sources (`+sourceColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			s.ID, s.RootID, s.RelPath, string(s.FileKind), s.SizeBytes, s.MTimeNS, s.ContentDigest,
			s.Generation, string(status), s.ScanGeneration, micro(s.CreatedAt), micro(s.UpdatedAt)); err != nil {
			return nil, fmt.Errorf("sqlite: upsert source (insert): %w", err)
		}
	}
	return r.ByPath(ctx, s.RootID, s.RelPath)
}

// MarkMissingNotSeen 只在本轮完整对账成功后调用：把 scan_generation 落后的来源标为 missing。
func (r *sourceRepo) MarkMissingNotSeen(ctx context.Context, rootID domain.RootID, scanGeneration int64, now time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources SET status = ?, updated_at = ?
		 WHERE root_id = ? AND scan_generation < ? AND status <> ?`,
		string(domain.SourceMissing), micro(now), rootID, scanGeneration, string(domain.SourceMissing))
	if err != nil {
		return 0, fmt.Errorf("sqlite: mark missing sources: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: mark missing sources: %w", err)
	}
	return n, nil
}

// SetStatus 更新来源状态。
func (r *sourceRepo) SetStatus(ctx context.Context, id domain.SourceID, status domain.SourceStatus, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources SET status = ?, updated_at = ? WHERE id = ?`,
		string(status), micro(now), id)
	if err != nil {
		return fmt.Errorf("sqlite: set source status: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// Rename 更新来源的相对路径（文件名同步改名后调用，ADR 0002）。
//
// 只写 rel_path 与 updated_at：ID / created_at / generation / digest 必须原样保留，
// 否则模型、标签与审核记录会跟着错位（ADR 0002 §决策 4 的反面）。
//
// 单条 UPDATE 即可表达三种结果：
//   - 0 行匹配 → 来源不存在，返回 domain.ErrNotFound；
//   - 撞 UNIQUE(root_id, rel_path) → 同根下目标路径已被另一来源占用，
//     返回 domain.ErrPreconditionFailed（调用方负责把文件改回去）；
//   - 目标与当前路径相同 → 匹配 1 行、无冲突，天然幂等，视为成功。
//
// 失败时 SQLite 不会部分写入该行，原路径保持不变。
func (r *sourceRepo) Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources SET rel_path = ?, updated_at = ? WHERE id = ?`,
		newRelPath, micro(now), id)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.ErrPreconditionFailed
		}
		return fmt.Errorf("sqlite: rename source: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}
