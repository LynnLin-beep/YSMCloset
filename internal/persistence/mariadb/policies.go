package mariadb

import (
	"context"
	"fmt"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// policyRepo 是受限标签策略：tag_policies 存在行即"受限"，tag_policy_groups 为允许组。
type policyRepo struct{ q querier }

// All 返回全部受限标签策略（含空允许集的行），供可见集解析与单条判定使用。
func (r *policyRepo) All(ctx context.Context) ([]domain.TagPolicy, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT p.tag_id, p.updated_at, g.group_id
		 FROM tag_policies p
		 LEFT JOIN tag_policy_groups g ON g.tag_id = p.tag_id
		 ORDER BY p.tag_id ASC, g.group_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list policies: %w", err)
	}
	defer rows.Close()

	out := []domain.TagPolicy{}
	byTag := map[domain.TagID]int{}
	for rows.Next() {
		var (
			tagID   domain.TagID
			updated int64
			groupID *string
		)
		if err := rows.Scan(&tagID, &updated, &groupID); err != nil {
			return nil, fmt.Errorf("mariadb: scan policy: %w", err)
		}
		idx, ok := byTag[tagID]
		if !ok {
			out = append(out, domain.TagPolicy{TagID: tagID, GroupIDs: []domain.GroupID{}, UpdatedAt: fromMicro(updated)})
			idx = len(out) - 1
			byTag[tagID] = idx
		}
		if groupID != nil {
			out[idx].GroupIDs = append(out[idx].GroupIDs, domain.GroupID(*groupID))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate policies: %w", err)
	}
	return out, nil
}

// ForTag 返回单个标签的策略；无策略行返回 domain.ErrNotFound（即该标签不受限）。
func (r *policyRepo) ForTag(ctx context.Context, tagID domain.TagID) (*domain.TagPolicy, error) {
	var updated int64
	if err := r.q.QueryRowContext(ctx,
		`SELECT updated_at FROM tag_policies WHERE tag_id = ?`, tagID).Scan(&updated); err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: policy for tag: %w", err)
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT group_id FROM tag_policy_groups WHERE tag_id = ? ORDER BY group_id ASC`, tagID)
	if err != nil {
		return nil, fmt.Errorf("mariadb: policy groups: %w", err)
	}
	defer rows.Close()
	p := &domain.TagPolicy{TagID: tagID, GroupIDs: []domain.GroupID{}, UpdatedAt: fromMicro(updated)}
	for rows.Next() {
		var g domain.GroupID
		if err := rows.Scan(&g); err != nil {
			return nil, fmt.Errorf("mariadb: scan policy group: %w", err)
		}
		p.GroupIDs = append(p.GroupIDs, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate policy groups: %w", err)
	}
	return p, nil
}

// Set 整体替换策略；空集合表示任何人都不可读（fail-closed）。
//
// 策略变更与 policy_epoch 递增在同一事务内提交：游标、SSE 与授权判定都依赖代次失效。
func (r *policyRepo) Set(ctx context.Context, tagID domain.TagID, groupIDs []domain.GroupID, now time.Time) error {
	at := micro(now)
	if _, err := r.q.ExecContext(ctx,
		`INSERT INTO tag_policies (tag_id, updated_at) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE updated_at = ?`,
		tagID, at, at); err != nil {
		return fmt.Errorf("mariadb: set policy: %w", err)
	}
	if _, err := r.q.ExecContext(ctx, `DELETE FROM tag_policy_groups WHERE tag_id = ?`, tagID); err != nil {
		return fmt.Errorf("mariadb: clear policy groups: %w", err)
	}
	for _, g := range groupIDs {
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO tag_policy_groups (tag_id, group_id) VALUES (?, ?)
			 ON DUPLICATE KEY UPDATE tag_id = tag_id`,
			tagID, g); err != nil {
			return fmt.Errorf("mariadb: add policy group: %w", err)
		}
	}
	return bumpEpoch(ctx, r.q, keyPolicyEpoch)
}

// Delete 删除策略：该标签从此不受限（需要显式管理员操作并留痕）。
func (r *policyRepo) Delete(ctx context.Context, tagID domain.TagID) error {
	res, err := r.q.ExecContext(ctx, `DELETE FROM tag_policies WHERE tag_id = ?`, tagID)
	if err != nil {
		return fmt.Errorf("mariadb: delete policy: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return bumpEpoch(ctx, r.q, keyPolicyEpoch)
}
