package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// sessionRepo 只持有令牌摘要（明文令牌从不落库，设计稿 §4.2）。
type sessionRepo struct{ q querier }

// Create 登记会话摘要。
func (r *sessionRepo) Create(ctx context.Context, s domain.Session) error {
	if len(s.TokenHash) == 0 {
		return fmt.Errorf("mariadb: session token hash must not be empty")
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at, last_seen_at)
		 VALUES (?, ?, ?, ?, ?)`,
		s.TokenHash, s.UserID, micro(s.CreatedAt), micro(s.ExpiresAt), micro(s.LastSeenAt))
	if err != nil {
		return fmt.Errorf("mariadb: create session: %w", err)
	}
	return nil
}

// ByTokenHash 按摘要查会话；不存在返回 domain.ErrNotFound。
func (r *sessionRepo) ByTokenHash(ctx context.Context, tokenHash []byte) (*domain.Session, error) {
	var (
		s                domain.Session
		created, expires int64
		lastSeen         sql.NullInt64
	)
	err := r.q.QueryRowContext(ctx,
		`SELECT token_hash, user_id, created_at, expires_at, last_seen_at
		 FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&s.TokenHash, &s.UserID, &created, &expires, &lastSeen)
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: session by token: %w", err)
	}
	s.CreatedAt = fromMicro(created)
	s.ExpiresAt = fromMicro(expires)
	if lastSeen.Valid {
		s.LastSeenAt = fromMicro(lastSeen.Int64)
	}
	return &s, nil
}

// Touch 刷新最近活动时间。
func (r *sessionRepo) Touch(ctx context.Context, tokenHash []byte, at time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`, micro(at), tokenHash)
	if err != nil {
		return fmt.Errorf("mariadb: touch session: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// Delete 删除单个会话（注销）。
func (r *sessionRepo) Delete(ctx context.Context, tokenHash []byte) error {
	_, err := r.q.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return fmt.Errorf("mariadb: delete session: %w", err)
	}
	return nil
}

// DeleteExpired 清理过期会话，返回删除行数。
func (r *sessionRepo) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, micro(now))
	if err != nil {
		return 0, fmt.Errorf("mariadb: delete expired sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mariadb: delete expired sessions: %w", err)
	}
	return n, nil
}

// DeleteByUser 在撤权或改密后失效该用户全部会话。
func (r *sessionRepo) DeleteByUser(ctx context.Context, userID domain.UserID) (int64, error) {
	res, err := r.q.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	if err != nil {
		return 0, fmt.Errorf("mariadb: delete sessions of user: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mariadb: delete sessions of user: %w", err)
	}
	return n, nil
}
