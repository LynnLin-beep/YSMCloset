package mariadb

import (
	"context"
	"fmt"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// rootRepo 是管理员配置的可信根目录。
type rootRepo struct{ q querier }

// rootColumns 不含生成列 path_hash（由 SHA2 生成，写入时不能显式赋值）。
const rootColumns = `id, path, label, enabled, trusted, filename_tags, created_at`

func scanRoot(s scanner) (*domain.Root, error) {
	var (
		r                              domain.Root
		enabled, trusted, filenameTags int
		created                        int64
	)
	if err := s.Scan(&r.ID, &r.Path, &r.Label, &enabled, &trusted, &filenameTags, &created); err != nil {
		return nil, err
	}
	r.Enabled = enabled != 0
	r.Trusted = trusted != 0
	r.FilenameTags = filenameTags != 0
	r.CreatedAt = fromMicro(created)
	return &r, nil
}

// Create 登记根目录；路径唯一（唯一键落在 path_hash 生成列上）。
func (r *rootRepo) Create(ctx context.Context, root domain.Root) error {
	enabled, trusted, filenameTags := 0, 0, 0
	if root.Enabled {
		enabled = 1
	}
	if root.Trusted {
		trusted = 1
	}
	if root.FilenameTags {
		filenameTags = 1
	}
	_, err := r.q.ExecContext(ctx,
		`INSERT INTO roots (`+rootColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		root.ID, root.Path, root.Label, enabled, trusted, filenameTags, micro(root.CreatedAt))
	if err != nil {
		return fmt.Errorf("mariadb: create root %q: %w", root.Path, err)
	}
	return nil
}

// Get 按 ID 取根目录。
func (r *rootRepo) Get(ctx context.Context, id domain.RootID) (*domain.Root, error) {
	root, err := scanRoot(r.q.QueryRowContext(ctx, `SELECT `+rootColumns+` FROM roots WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: root by id: %w", err)
	}
	return root, nil
}

// List 返回全部根目录（首版根数量很小，不分页）。
func (r *rootRepo) List(ctx context.Context) ([]domain.Root, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT `+rootColumns+` FROM roots ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list roots: %w", err)
	}
	defer rows.Close()
	out := []domain.Root{}
	for rows.Next() {
		root, err := scanRoot(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan root: %w", err)
		}
		out = append(out, *root)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate roots: %w", err)
	}
	return out, nil
}

// SetEnabled 启用/停用根目录。停用不等于删除来源记录（对账仍可核对）。
func (r *rootRepo) SetEnabled(ctx context.Context, id domain.RootID, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	res, err := r.q.ExecContext(ctx, `UPDATE roots SET enabled = ? WHERE id = ?`, v, id)
	if err != nil {
		return fmt.Errorf("mariadb: set root enabled: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetFilenameTags 开启/关闭该根的「文件名 ↔ 自定义标签」双向同步（ADR 0002）。
//
// 开启意味着本管理器会重命名该根下的源文件，属于破坏性写操作：
// 变更必须由应用层写审计（app.SetFilenameTags），仓储只负责持久化。
func (r *rootRepo) SetFilenameTags(ctx context.Context, id domain.RootID, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	res, err := r.q.ExecContext(ctx, `UPDATE roots SET filename_tags = ? WHERE id = ?`, v, id)
	if err != nil {
		return fmt.Errorf("mariadb: set root filename tags: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// SetTrusted 设置根目录的可信标记。
//
// 这是一次安全相关的状态变更：置 true 表示允许在无沙箱时解码该根的内容，
// 变更必须由应用层写审计（app.SetRootTrusted），仓储只负责持久化。
func (r *rootRepo) SetTrusted(ctx context.Context, id domain.RootID, trusted bool) error {
	v := 0
	if trusted {
		v = 1
	}
	res, err := r.q.ExecContext(ctx, `UPDATE roots SET trusted = ? WHERE id = ?`, v, id)
	if err != nil {
		return fmt.Errorf("mariadb: set root trusted: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}
