package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// bindingRepo 实现 app.BindingRepo。
//
// 与其它仓储不同，它不挂在 app.Tx 上：绑定是独立的小表，且只在管理用例里使用，
// 挂进 Tx 会强迫所有测试桩实现它（收益低于成本）。
type bindingRepo struct{ q querier }

var _ app.BindingRepo = (*bindingRepo)(nil)

const bindingColumns = `id, package_source_id, plain_source_id, package_digest, package_version,
	created_by, created_at, invalidated_at, invalidated_reason`

func scanBinding(s scanner) (*domain.PreviewBinding, error) {
	var (
		b           domain.PreviewBinding
		created     int64
		invalidated *int64
	)
	if err := s.Scan(&b.ID, &b.PackageSourceID, &b.PlainSourceID, &b.PackageDigest, &b.PackageVersion,
		&b.CreatedBy, &created, &invalidated, &b.InvalidReason); err != nil {
		return nil, err
	}
	b.CreatedAt = fromMicro(created)
	if invalidated != nil {
		t := fromMicro(*invalidated)
		b.InvalidatedAt = &t
	}
	return &b, nil
}

// Create 建立绑定；同一原包已有有效绑定时返回 domain.ErrPreconditionFailed。
func (r *bindingRepo) Create(ctx context.Context, b domain.PreviewBinding) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO preview_bindings (`+bindingColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, NULL, '')`,
		b.ID, b.PackageSourceID, b.PlainSourceID, b.PackageDigest, b.PackageVersion,
		b.CreatedBy, micro(b.CreatedAt))
	if err != nil {
		if isUniqueViolation(err) {
			return domain.ErrPreconditionFailed
		}
		return fmt.Errorf("sqlite: create binding: %w", err)
	}
	return nil
}

// Get 按 ID 取绑定。
func (r *bindingRepo) Get(ctx context.Context, id string) (*domain.PreviewBinding, error) {
	b, err := scanBinding(r.q.QueryRowContext(ctx, `SELECT `+bindingColumns+` FROM preview_bindings WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: binding by id: %w", err)
	}
	return b, nil
}

// ByPackage 取某原包当前的有效绑定（无则 ErrNotFound）。
func (r *bindingRepo) ByPackage(ctx context.Context, packageSourceID domain.SourceID) (*domain.PreviewBinding, error) {
	b, err := scanBinding(r.q.QueryRowContext(ctx,
		`SELECT `+bindingColumns+` FROM preview_bindings
		 WHERE package_source_id = ? AND invalidated_at IS NULL`, packageSourceID))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: binding by package: %w", err)
	}
	return b, nil
}

// List 返回绑定（含已失效），按创建时间倒序。
func (r *bindingRepo) List(ctx context.Context, limit int) ([]domain.PreviewBinding, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+bindingColumns+` FROM preview_bindings ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list bindings: %w", err)
	}
	defer rows.Close()
	out := []domain.PreviewBinding{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan binding: %w", err)
		}
		out = append(out, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate bindings: %w", err)
	}
	return out, nil
}

// Invalidate 失效一个绑定；已失效时幂等返回。
func (r *bindingRepo) Invalidate(ctx context.Context, id, reason string, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE preview_bindings SET invalidated_at = ?, invalidated_reason = ?
		 WHERE id = ? AND invalidated_at IS NULL`, micro(now), reason, id)
	if err != nil {
		return fmt.Errorf("sqlite: invalidate binding: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		// 已失效或不存在：区分一下，方便调用方判 404。
		var exists int
		if qerr := r.q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM preview_bindings WHERE id = ?`, id).Scan(&exists); qerr != nil {
			return fmt.Errorf("sqlite: check binding: %w", qerr)
		}
		if exists == 0 {
			return domain.ErrNotFound
		}
	}
	return nil
}

// InvalidateByPackageDigestMismatch 在来源内容变化后失效不再匹配的绑定。
func (r *bindingRepo) InvalidateByPackageDigestMismatch(ctx context.Context, packageSourceID domain.SourceID, currentDigest string, now time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx,
		`UPDATE preview_bindings SET invalidated_at = ?, invalidated_reason = ?
		 WHERE package_source_id = ? AND invalidated_at IS NULL AND package_digest <> ?`,
		micro(now), "PACKAGE_DIGEST_CHANGED", packageSourceID, currentDigest)
	if err != nil {
		return 0, fmt.Errorf("sqlite: invalidate stale bindings: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil
	}
	return n, nil
}

// isUniqueViolation 判断是否唯一约束冲突（modernc.org/sqlite 的报错文本包含 UNIQUE）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE")
}
