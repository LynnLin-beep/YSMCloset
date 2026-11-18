package sqlite

import (
	"context"
	"fmt"
	"time"
)

// settingsRepo 维护 policy_epoch / catalog_epoch。
//
// 代次必须与业务变更在同一事务内递增：游标与 SSE 都靠它判断"世界变了"。
type settingsRepo struct{ q querier }

const (
	keyPolicyEpoch  = "policy_epoch"
	keyCatalogEpoch = "catalog_epoch"
)

// Epochs 返回当前策略代次与目录代次。
func (r *settingsRepo) Epochs(ctx context.Context) (int64, int64, error) {
	p, err := r.read(ctx, keyPolicyEpoch)
	if err != nil {
		return 0, 0, err
	}
	c, err := r.read(ctx, keyCatalogEpoch)
	if err != nil {
		return 0, 0, err
	}
	return p, c, nil
}

// BumpPolicy 递增策略代次（组、成员、受限标签策略变更时调用）。
func (r *settingsRepo) BumpPolicy(ctx context.Context, now time.Time) error {
	return bumpEpoch(ctx, r.q, keyPolicyEpoch)
}

// BumpCatalog 递增目录代次（发布、状态与标签变更时调用）。
func (r *settingsRepo) BumpCatalog(ctx context.Context, now time.Time) error {
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

func (r *settingsRepo) read(ctx context.Context, key string) (int64, error) {
	var v int64
	err := r.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err != nil {
		if errNotFound(err) {
			return 0, fmt.Errorf("sqlite: settings key %q missing: %w", key, err)
		}
		return 0, fmt.Errorf("sqlite: read settings %q: %w", key, err)
	}
	return v, nil
}

// bumpEpoch 原子递增给定代次键；由 SetState / Publish / 策略写入在同一事务内调用。
func bumpEpoch(ctx context.Context, q querier, key string) error {
	res, err := q.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, 2)
		 ON CONFLICT (key) DO UPDATE SET value = settings.value + 1`, key)
	if err != nil {
		return fmt.Errorf("sqlite: bump %s: %w", key, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("sqlite: bump %s: no rows affected", key)
	}
	return nil
}
