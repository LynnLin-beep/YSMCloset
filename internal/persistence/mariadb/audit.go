package mariadb

import (
	"context"
	"fmt"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// auditRepo 追加与查询审计。审计内容不含 token、完整本机路径、资产正文或敏感预览。
type auditRepo struct{ q querier }

const auditColumns = `id, actor_user_id, action, object_type, object_id, detail, at`

// Append 追加一条审计事件（只增不改）。
func (r *auditRepo) Append(ctx context.Context, e domain.AuditEvent) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO audit_events (`+auditColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.ActorUserID, e.Action, e.ObjectType, e.ObjectID, e.Detail, micro(e.At))
	if err != nil {
		return fmt.Errorf("mariadb: append audit event: %w", err)
	}
	return nil
}

// List 按 at DESC, id ASC 返回一页审计。
//
// 游标 AfterID 指向上一页最后一条；谓词按 (at, id) 严格向后，避免同一微秒内的重复/遗漏。
func (r *auditRepo) List(ctx context.Context, f domain.AuditFilter) ([]domain.AuditEvent, error) {
	query := `SELECT ` + auditColumns + ` FROM audit_events WHERE 1 = 1`
	args := []any{}

	if f.Action != "" {
		query += ` AND action = ?`
		args = append(args, f.Action)
	}
	if f.ObjectType != "" {
		query += ` AND object_type = ?`
		args = append(args, f.ObjectType)
	}
	if f.ObjectID != "" {
		query += ` AND object_id = ?`
		args = append(args, f.ObjectID)
	}
	if f.Since != nil {
		query += ` AND at >= ?`
		args = append(args, micro(*f.Since))
	}
	if f.Until != nil {
		query += ` AND at <= ?`
		args = append(args, micro(*f.Until))
	}
	if f.AfterID != "" {
		var ts int64
		if err := r.q.QueryRowContext(ctx, `SELECT at FROM audit_events WHERE id = ?`, f.AfterID).Scan(&ts); err != nil {
			if errNotFound(err) {
				return nil, domain.ErrNotFound
			}
			return nil, fmt.Errorf("mariadb: audit cursor: %w", err)
		}
		query += ` AND (at < ? OR (at = ? AND id > ?))`
		args = append(args, ts, ts, string(f.AfterID))
	}
	query += ` ORDER BY at DESC, id ASC LIMIT ?`
	args = append(args, normalizeLimit(f.Limit))

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list audit events: %w", err)
	}
	defer rows.Close()
	out := []domain.AuditEvent{}
	for rows.Next() {
		var (
			e  domain.AuditEvent
			at int64
		)
		if err := rows.Scan(&e.ID, &e.ActorUserID, &e.Action, &e.ObjectType, &e.ObjectID, &e.Detail, &at); err != nil {
			return nil, fmt.Errorf("mariadb: scan audit event: %w", err)
		}
		e.At = fromMicro(at)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate audit events: %w", err)
	}
	return out, nil
}
