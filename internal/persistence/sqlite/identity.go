package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// identityRepo 是用户、组与成员关系。
type identityRepo struct{ q querier }

const userColumns = `id, username, password_hash, role, active, row_version, created_at, updated_at`

// scanner 是 *sql.Row / *sql.Rows 的公共最小接口。
type scanner interface{ Scan(dest ...any) error }

func scanUser(s scanner) (*domain.User, error) {
	var (
		u               domain.User
		active          int
		created, update int64
	)
	if err := s.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &active, &u.RowVersion, &created, &update); err != nil {
		return nil, err
	}
	u.Active = active != 0
	u.CreatedAt = fromMicro(created)
	u.UpdatedAt = fromMicro(update)
	return &u, nil
}

// UserByID 按不透明 ID 取账户。
func (r *identityRepo) UserByID(ctx context.Context, id domain.UserID) (*domain.User, error) {
	u, err := scanUser(r.q.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: user by id: %w", err)
	}
	return u, nil
}

// UserByUsername 按用户名取账户（登录与用户枚举防护用）。
func (r *identityRepo) UserByUsername(ctx context.Context, username string) (*domain.User, error) {
	u, err := scanUser(r.q.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE username = ?`, username))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: user by username: %w", err)
	}
	return u, nil
}

// CreateUser 新建账户；用户名冲突返回错误（上层映射为 422/409）。
func (r *identityRepo) CreateUser(ctx context.Context, u domain.User) error {
	active := 0
	if u.Active {
		active = 1
	}
	rowVersion := u.RowVersion
	if rowVersion <= 0 {
		rowVersion = 1
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, role, active, row_version, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.PasswordHash, u.Role, active, rowVersion, micro(u.CreatedAt), micro(u.UpdatedAt))
	if err != nil {
		return fmt.Errorf("sqlite: create user %q: %w", u.Username, err)
	}
	return nil
}

// UpdateUserRole 以 row_version 做 CAS 并返回新版本。
func (r *identityRepo) UpdateUserRole(ctx context.Context, id domain.UserID, role domain.Role, expected int64, now time.Time) (int64, error) {
	return r.updateUserCAS(ctx, id, "role = ?", []any{string(role)}, expected, now)
}

// UpdateUserActive 启用/禁用账户，返回新版本。
func (r *identityRepo) UpdateUserActive(ctx context.Context, id domain.UserID, active bool, expected int64, now time.Time) (int64, error) {
	v := 0
	if active {
		v = 1
	}
	return r.updateUserCAS(ctx, id, "active = ?", []any{v}, expected, now)
}

// updateUserCAS 是角色/启用状态的公共 CAS 实现。
func (r *identityRepo) updateUserCAS(ctx context.Context, id domain.UserID, set string, setArgs []any, expected int64, now time.Time) (int64, error) {
	args := append([]any{}, setArgs...)
	args = append(args, micro(now), string(id), expected)
	res, err := r.q.ExecContext(ctx,
		`UPDATE users SET `+set+`, row_version = row_version + 1, updated_at = ?
		 WHERE id = ? AND row_version = ?`, args...)
	if err != nil {
		return 0, fmt.Errorf("sqlite: update user %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: update user %s: %w", id, err)
	}
	if affected == 0 {
		return 0, r.classifyUserWrite(ctx, id)
	}
	return r.userRowVersion(ctx, id)
}

// UpdateUserPassword 只更新口令摘要。
//
// 契约缺口：该端口方法既没有 expectedRowVersion 也没有返回新版本，因此无法独立做
// 412 判定。实现上不递增 row_version，也不做 CAS；调用方若需要并发保护，必须在
// 同一事务内先用 UpdateUserRole/UpdateUserActive 完成 CAS，或先读账户版本再校验。
func (r *identityRepo) UpdateUserPassword(ctx context.Context, id domain.UserID, passwordHash string, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`,
		passwordHash, micro(now), id)
	if err != nil {
		return fmt.Errorf("sqlite: update user password %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: update user password %s: %w", id, err)
	}
	if affected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// ListUsers 按 ID 升序返回一页账户。
func (r *identityRepo) ListUsers(ctx context.Context, afterID domain.UserID, limit int) ([]domain.User, error) {
	// 非空 afterID 必须指向真实账户（语义与 MariaDB 版逐条一致）：坏游标报 ErrNotFound，
	// 而不是因为 `WHERE id > ?` 无约束效果而静默返回第一页（那会让客户端无限翻页）。
	if afterID != "" {
		var one int
		err := r.q.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, string(afterID)).Scan(&one)
		switch {
		case errNotFound(err):
			return nil, domain.ErrNotFound
		case err != nil:
			return nil, fmt.Errorf("sqlite: user cursor: %w", err)
		}
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+userColumns+` FROM users WHERE id > ? ORDER BY id ASC LIMIT ?`,
		string(afterID), normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("sqlite: list users: %w", err)
	}
	defer rows.Close()
	var out []domain.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan user: %w", err)
		}
		out = append(out, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate users: %w", err)
	}
	return out, nil
}

func (r *identityRepo) userRowVersion(ctx context.Context, id domain.UserID) (int64, error) {
	var v int64
	if err := r.q.QueryRowContext(ctx, `SELECT row_version FROM users WHERE id = ?`, id).Scan(&v); err != nil {
		if errNotFound(err) {
			return 0, domain.ErrNotFound
		}
		return 0, fmt.Errorf("sqlite: read user row_version: %w", err)
	}
	return v, nil
}

// classifyUserWrite 区分"不存在"与"版本冲突"：先 404 后 412。
func (r *identityRepo) classifyUserWrite(ctx context.Context, id domain.UserID) error {
	var current int64
	err := r.q.QueryRowContext(ctx, `SELECT row_version FROM users WHERE id = ?`, id).Scan(&current)
	if err != nil {
		if errNotFound(err) {
			return domain.ErrNotFound
		}
		return fmt.Errorf("sqlite: classify user write: %w", err)
	}
	return domain.ErrPreconditionFailed
}

// GroupByID 按 ID 取用户组。
func (r *identityRepo) GroupByID(ctx context.Context, id domain.GroupID) (*domain.Group, error) {
	return r.groupBy(ctx, `id = ?`, id)
}

// GroupByName 按名称取用户组。
func (r *identityRepo) GroupByName(ctx context.Context, name string) (*domain.Group, error) {
	return r.groupBy(ctx, `name = ?`, name)
}

func (r *identityRepo) groupBy(ctx context.Context, where string, arg any) (*domain.Group, error) {
	var (
		g       domain.Group
		created int64
	)
	err := r.q.QueryRowContext(ctx,
		`SELECT id, name, created_at FROM groups WHERE `+where, arg).Scan(&g.ID, &g.Name, &created)
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: group lookup: %w", err)
	}
	g.CreatedAt = fromMicro(created)
	return &g, nil
}

// CreateGroup 新建用户组。
func (r *identityRepo) CreateGroup(ctx context.Context, g domain.Group) error {
	created := g.CreatedAt
	if created.IsZero() {
		created = time.UnixMicro(0).UTC()
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO groups (id, name, created_at) VALUES (?, ?, ?)`,
		g.ID, g.Name, micro(created))
	if err != nil {
		return fmt.Errorf("sqlite: create group %q: %w", g.Name, err)
	}
	return nil
}

// ListGroups 按创建时间返回一页用户组。
func (r *identityRepo) ListGroups(ctx context.Context, limit int) ([]domain.Group, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT id, name, created_at FROM groups ORDER BY name ASC LIMIT ?`, normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("sqlite: list groups: %w", err)
	}
	defer rows.Close()
	var out []domain.Group
	for rows.Next() {
		var (
			g       domain.Group
			created int64
		)
		if err := rows.Scan(&g.ID, &g.Name, &created); err != nil {
			return nil, fmt.Errorf("sqlite: scan group: %w", err)
		}
		g.CreatedAt = fromMicro(created)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate groups: %w", err)
	}
	return out, nil
}

// GroupsOfUser 返回用户所属组（按 ID 排序，便于稳定比较）。
func (r *identityRepo) GroupsOfUser(ctx context.Context, userID domain.UserID) ([]domain.GroupID, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT group_id FROM memberships WHERE user_id = ? ORDER BY group_id ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: groups of user: %w", err)
	}
	defer rows.Close()
	var out []domain.GroupID
	for rows.Next() {
		var id domain.GroupID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sqlite: scan group id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate groups of user: %w", err)
	}
	return out, nil
}

// MembersOfGroup 返回组成员。
func (r *identityRepo) MembersOfGroup(ctx context.Context, groupID domain.GroupID) ([]domain.UserID, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT user_id FROM memberships WHERE group_id = ? ORDER BY user_id ASC`, groupID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: members of group: %w", err)
	}
	defer rows.Close()
	var out []domain.UserID
	for rows.Next() {
		var id domain.UserID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("sqlite: scan user id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate members: %w", err)
	}
	return out, nil
}

// AddMember 加入组（幂等）。
func (r *identityRepo) AddMember(ctx context.Context, groupID domain.GroupID, userID domain.UserID) error {
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO memberships (user_id, group_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
		userID, groupID)
	if err != nil {
		return fmt.Errorf("sqlite: add member: %w", err)
	}
	return nil
}

// RemoveMember 移出组（幂等）。
func (r *identityRepo) RemoveMember(ctx context.Context, groupID domain.GroupID, userID domain.UserID) error {
	_, err := r.q.ExecContext(ctx,
		`DELETE FROM memberships WHERE group_id = ? AND user_id = ?`, groupID, userID)
	if err != nil {
		return fmt.Errorf("sqlite: remove member: %w", err)
	}
	return nil
}

// normalizeLimit 统一分页上限：非正数取默认值，过大则封顶，避免无界查询。
func normalizeLimit(limit int) int {
	const (
		defaultLimit = 50
		maxLimit     = 500
	)
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}
