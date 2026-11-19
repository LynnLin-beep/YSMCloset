package mariadb

import (
	"context"
	"fmt"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// sourceRepo 是来源登记与对账状态。
type sourceRepo struct{ q querier }

// sourceColumns 不含生成列 rel_path_hash。
const sourceColumns = `id, root_id, rel_path, file_kind, size_bytes, mtime_ns, content_digest,
	generation, status, scan_generation, created_at, updated_at`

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
		return nil, fmt.Errorf("mariadb: source by id: %w", err)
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
		return nil, fmt.Errorf("mariadb: source by path: %w", err)
	}
	return src, nil
}

// ListByRoot 返回根下全部来源（对账需要全量集合，按相对路径排序保证稳定）。
func (r *sourceRepo) ListByRoot(ctx context.Context, rootID domain.RootID) ([]domain.Source, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+sourceColumns+` FROM sources WHERE root_id = ? ORDER BY rel_path ASC`, rootID)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list sources: %w", err)
	}
	defer rows.Close()
	out := []domain.Source{}
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan source: %w", err)
		}
		out = append(out, *src)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate sources: %w", err)
	}
	return out, nil
}

// Upsert 按 (root_id, rel_path) 写入并返回持久化后的记录。
//
// 语义（与 sqlite 版一致）：已存在则更新文件身份提示、代次与扫描代次；status 为空时
// 保留既有状态（避免把已审核通过的 active 误降级为 pending）。
//
// 方言差异：MariaDB 没有「UPDATE 未匹配后 INSERT」的原子写法，因此在 INSERT 撞到
// 唯一键（并发对账）时回退成一次 UPDATE，再按路径回读。
func (r *sourceRepo) Upsert(ctx context.Context, s domain.Source) (*domain.Source, error) {
	if s.ID == "" {
		return nil, fmt.Errorf("mariadb: source id is required")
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
		return nil, fmt.Errorf("mariadb: upsert source (update): %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("mariadb: upsert source (update): %w", err)
	}
	if affected == 0 {
		status := s.Status
		if status == "" {
			status = domain.SourcePending
		}
		_, err := r.q.ExecContext(ctx,
			`INSERT INTO sources (`+sourceColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			s.ID, s.RootID, s.RelPath, string(s.FileKind), s.SizeBytes, s.MTimeNS, s.ContentDigest,
			s.Generation, string(status), s.ScanGeneration, micro(s.CreatedAt), micro(s.UpdatedAt))
		if err != nil {
			// 并发对账可能抢先插入同一路径：回退成更新，而不是把 1062 抛给上层。
			if !isDuplicateKey(err) {
				return nil, fmt.Errorf("mariadb: upsert source (insert): %w", err)
			}
			if _, err := r.q.ExecContext(ctx,
				`UPDATE sources
				 SET file_kind = ?, size_bytes = ?, mtime_ns = ?, content_digest = ?,
				     generation = ?, status = COALESCE(NULLIF(?, ''), status), scan_generation = ?, updated_at = ?
				 WHERE root_id = ? AND rel_path = ?`,
				string(s.FileKind), s.SizeBytes, s.MTimeNS, s.ContentDigest,
				s.Generation, string(s.Status), s.ScanGeneration, micro(s.UpdatedAt),
				s.RootID, s.RelPath); err != nil {
				return nil, fmt.Errorf("mariadb: upsert source (retry update): %w", err)
			}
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
		return 0, fmt.Errorf("mariadb: mark missing sources: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mariadb: mark missing sources: %w", err)
	}
	return n, nil
}

// SetStatus 更新来源状态。
func (r *sourceRepo) SetStatus(ctx context.Context, id domain.SourceID, status domain.SourceStatus, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources SET status = ?, updated_at = ? WHERE id = ?`,
		string(status), micro(now), id)
	if err != nil {
		return fmt.Errorf("mariadb: set source status: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}
