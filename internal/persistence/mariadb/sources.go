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
// Upsert 按 (root_id, rel_path) 写入来源；返回持久化后的记录。
//
// 为什么是单条 INSERT … ON DUPLICATE KEY UPDATE 而不是「先 UPDATE 再 INSERT」：
// 在 REPEATABLE READ 下，对**不存在的行**执行 UPDATE 会在索引区间上加间隙锁，
// 多个 worker 并发登记同根目录的不同路径时极易 1213 死锁（性能基线实测必现）。
//
// 并发插入同一唯一索引区间仍可能死锁（insert-intention 锁冲突是 InnoDB 的预期行为），
// 因此外面套了有界重试。
//
// 契约：不覆盖既有行的 id 与 created_at；**空状态表示"保留既有状态"**——
// 所以插入分支用 pending，更新分支用调用方原样传入的值（空串时保留原值）。
func (r *sourceRepo) Upsert(ctx context.Context, s domain.Source) (*domain.Source, error) {
	if s.ID == "" {
		return nil, fmt.Errorf("mariadb: source id is required")
	}
	insertStatus := s.Status
	if insertStatus == "" {
		insertStatus = domain.SourcePending
	}
	err := retryOnDeadlock(ctx, 3, func() error {
		_, execErr := r.q.ExecContext(ctx,
			`INSERT INTO sources (`+sourceColumns+`)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON DUPLICATE KEY UPDATE
			   file_kind = VALUES(file_kind),
			   size_bytes = VALUES(size_bytes),
			   mtime_ns = VALUES(mtime_ns),
			   content_digest = VALUES(content_digest),
			   generation = VALUES(generation),
			   status = COALESCE(NULLIF(?, ''), status),
			   scan_generation = VALUES(scan_generation),
			   updated_at = VALUES(updated_at)`,
			s.ID, s.RootID, s.RelPath, string(s.FileKind), s.SizeBytes, s.MTimeNS, s.ContentDigest,
			s.Generation, string(insertStatus), s.ScanGeneration, micro(s.CreatedAt), micro(s.UpdatedAt),
			string(s.Status))
		return execErr
	})
	if err != nil {
		return nil, fmt.Errorf("mariadb: upsert source: %w", err)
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

// Rename 更新来源的相对路径（文件名同步改名后调用，ADR 0002）。
//
// 只写 rel_path 与 updated_at：ID / created_at / generation / digest 必须原样保留，
// 否则模型、标签与审核记录会跟着错位（ADR 0002 §决策 4 的反面）。
//
// 方言说明：rel_path_hash 是 STORED 生成列，改 rel_path 时由 MariaDB 自动重算，
// 因此唯一键 uk_sources_root_path(root_id, rel_path_hash) 会在同一条 UPDATE 上生效——
// 不需要（也不能）显式写生成列。
//
// 单条 UPDATE 即可表达三种结果：
//   - 0 行匹配（ClientFoundRows 下即「匹配」行数为 0）→ 来源不存在，返回 domain.ErrNotFound；
//   - 撞唯一键（1062/1586）→ 同根下目标路径已被另一来源占用，返回
//     domain.ErrPreconditionFailed（不是 500：调用方据此把文件改回去）；
//   - 目标与当前路径相同 → 匹配 1 行、无冲突，天然幂等，视为成功。
//
// 失败时该行不会留下部分写入，原路径保持不变。
func (r *sourceRepo) Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sources SET rel_path = ?, updated_at = ? WHERE id = ?`,
		newRelPath, micro(now), id)
	if err != nil {
		if isDuplicateKey(err) {
			return domain.ErrPreconditionFailed
		}
		return fmt.Errorf("mariadb: rename source: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}
