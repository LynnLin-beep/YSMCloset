package mariadb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// groupRepo 实现 app.GroupRepo：模型组（同一模型的多个版本，ADR 0003）。
//
// 组只是展示与选择层：本仓储不做任何可见性判定，也不因此获得资产读取能力
// （预览仍走 models 的可见性判定）。管理端读取用 Members。
type groupRepo struct{ q querier }

var _ app.GroupRepo = (*groupRepo)(nil)

// groupColumns 是组的列；member_count 用相关子查询补（管理端视图，不受可见性限制）。
//
// 用相关子查询而不是 JOIN + GROUP BY：group 表很小，而聚合写法会让每次 Get 都多一次
// 临时表；单行查询多一次主键前缀查找更便宜（models 上有 idx_models_group_version）。
const groupColumns = `g.id, g.group_key, g.title, g.manual, g.created_at,
	(SELECT COUNT(*) FROM models gm WHERE gm.group_id = g.id) AS member_count`

func scanGroup(s scanner) (*domain.ModelGroup, error) {
	var (
		g       domain.ModelGroup
		manual  int
		created int64
	)
	if err := s.Scan(&g.ID, &g.GroupKey, &g.Title, &manual, &created, &g.MemberCount); err != nil {
		return nil, err
	}
	g.Manual = manual != 0
	g.CreatedAt = fromMicro(created)
	return &g, nil
}

// Groups 返回模型组仓储（组合根注入 app.Deps.Groups 用）。
//
// 与 Bindings 同形：挂在 *DB 上，不强迫所有测试桩实现 Tx.Groups()；事务内的调用方
// 走 Tx.Groups()，与目录写入共享同一快照（见 db.go 的 tx 实现）。
func (db *DB) Groups() app.GroupRepo { return &groupRepo{q: db.sql} }

// groupIDFor 由组键确定性地派生组 ID：「mg_」+ 组键 SHA-256 的前 32 位十六进制。
//
// 确定性而不是随机：同一 groupKey 在任何入口（ingest 自动分组、历史回填、管理端并入）
// 都对应同一个 id，Ensure 天然幂等，也不需要在 INSERT 冲突后猜"别人插的是哪一条"。
// 长度 35 与列宽 VARCHAR(40) 相符。
func groupIDFor(groupKey string) domain.ModelGroupID {
	sum := sha256.Sum256([]byte(groupKey))
	return domain.ModelGroupID("mg_" + hex.EncodeToString(sum[:16]))
}

// Ensure 按组键取或建，返回持久化后的组。
//
// 幂等且**不覆盖**已有 title/manual：自动分组只负责建立，人工改名后（manual=1）
// 标题必须保留（ADR 0003 §1："组内标题取最早出现的原文写法"）。
// 用 INSERT ... ON DUPLICATE KEY UPDATE id = id 而不是 INSERT IGNORE：后者会吞掉
// 其它错误（见 db.go 包注释第 7 条）。
func (r *groupRepo) Ensure(ctx context.Context, groupKey, title string, now time.Time) (*domain.ModelGroup, error) {
	key := strings.TrimSpace(groupKey)
	if key == "" {
		return nil, fmt.Errorf("mariadb: ensure model group: empty group key")
	}
	if strings.TrimSpace(title) == "" {
		title = key
	}
	// 并发 Ensure 同一组键会撞唯一索引区间（insert-intention 锁），InnoDB 报 1213 是
	// 预期行为，标准做法是有界重试整个语句（与 sources.Upsert 同口径）。
	err := retryOnDeadlock(ctx, 3, func() error {
		_, execErr := r.q.ExecContext(ctx,
			`INSERT INTO model_groups (id, group_key, title, manual, created_at)
			 VALUES (?, ?, ?, 0, ?)
			 ON DUPLICATE KEY UPDATE id = id`,
			string(groupIDFor(key)), key, title, micro(now))
		return execErr
	})
	if err != nil {
		return nil, fmt.Errorf("mariadb: ensure model group %q: %w", key, err)
	}
	return r.byKey(ctx, key)
}

// byKey 按组键读回组（走 group_key_hash 的唯一索引，而不是扫 group_key）。
func (r *groupRepo) byKey(ctx context.Context, groupKey string) (*domain.ModelGroup, error) {
	group, err := scanGroup(r.q.QueryRowContext(ctx,
		`SELECT `+groupColumns+` FROM model_groups g WHERE g.group_key_hash = SHA2(?, 256)`, groupKey))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: model group by key: %w", err)
	}
	return group, nil
}

// Get 按 ID 取组；不存在返回 domain.ErrNotFound。
func (r *groupRepo) Get(ctx context.Context, id domain.ModelGroupID) (*domain.ModelGroup, error) {
	group, err := scanGroup(r.q.QueryRowContext(ctx,
		`SELECT `+groupColumns+` FROM model_groups g WHERE g.id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("mariadb: model group by id: %w", err)
	}
	return group, nil
}

// List 返回全部组（仅管理端；MemberCount 是全量成员数）。
func (r *groupRepo) List(ctx context.Context) ([]domain.ModelGroup, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+groupColumns+` FROM model_groups g ORDER BY g.created_at ASC, g.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("mariadb: list model groups: %w", err)
	}
	defer rows.Close()
	out := []domain.ModelGroup{}
	for rows.Next() {
		group, err := scanGroup(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan model group: %w", err)
		}
		out = append(out, *group)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate model groups: %w", err)
	}
	return out, nil
}

// Rename 改组标题并置 manual=1（人工命名后自动分组不再覆盖）。
func (r *groupRepo) Rename(ctx context.Context, id domain.ModelGroupID, title string, now time.Time) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE model_groups SET title = ?, manual = 1 WHERE id = ?`, title, id)
	if err != nil {
		return fmt.Errorf("mariadb: rename model group %s: %w", id, err)
	}
	// ClientFoundRows 下同值 UPDATE 仍算匹配，因此 0 行只可能是"组不存在"。
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// AssignMembers 把模型移入组（groupID 为空表示移出到"独立"），并设置 group_locked。
//
// 逐条 UPDATE 而不是一条 IN：一是要按模型报 ErrNotFound（端口要求"不静默忽略"），
// 二是保持与 ingest 的单行写入同形，锁粒度一致。
//
// now 目前不写入：成员调整只改 models 的两列，组没有 updated_at（ADR 0003 §3）。
func (r *groupRepo) AssignMembers(ctx context.Context, groupID domain.ModelGroupID, modelIDs []domain.ModelID, locked bool, now time.Time) error {
	if len(modelIDs) == 0 {
		return nil
	}
	lockedFlag := 0
	if locked {
		lockedFlag = 1
	}
	var group any // nil = 移出到独立（group_id NULL）
	if groupID != "" {
		// 先确认组存在：否则 FK 报的是"外键约束失败"，调用方拿不到 ErrNotFound，
		// 管理端会把 404 误报成 500。
		if _, err := r.Get(ctx, groupID); err != nil {
			return err
		}
		group = string(groupID)
	}
	for _, id := range modelIDs {
		res, err := r.q.ExecContext(ctx,
			`UPDATE models SET group_id = ?, group_locked = ? WHERE id = ?`, group, lockedFlag, id)
		if err != nil {
			return fmt.Errorf("mariadb: assign model %s to group: %w", id, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return domain.ErrNotFound
		}
	}
	return nil
}

// Members 返回组内成员（每个版本一行 ModelSummary，含版本号与版本数）。
//
// 管理端视图：不做可见性收敛（MemberCount 与 Members 都是全量成员），但也不因此
// 获得资产读取能力——预览仍走 /models/{id} 的可见性判定。
func (r *groupRepo) Members(ctx context.Context, id domain.ModelGroupID) ([]domain.ModelSummary, error) {
	if _, err := r.Get(ctx, id); err != nil {
		return nil, err
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+modelRowColumns+`, COALESCE(pr.capabilities, '{}'),
		        (SELECT COUNT(*) FROM models mc WHERE mc.group_id = m.group_id) AS version_count
		   FROM models m
		   JOIN sources s ON s.id = m.source_id
		   LEFT JOIN model_groups g ON g.id = m.group_id
		   LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id
		  WHERE m.group_id = ?
		  ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("mariadb: model group members: %w", err)
	}
	defer rows.Close()

	type member struct {
		row          *modelRow
		capabilities string
		versions     int
	}
	collected := []member{}
	ids := []domain.ModelID{}
	for rows.Next() {
		var capabilities string
		var versions int
		row, err := scanModelRow(rows, &capabilities, &versions)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan group member: %w", err)
		}
		collected = append(collected, member{row: row, capabilities: capabilities, versions: versions})
		ids = append(ids, row.model.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate group members: %w", err)
	}

	tags, err := (&modelRepo{q: r.q}).tagsForModels(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]domain.ModelSummary, 0, len(collected))
	for _, m := range collected {
		summary := m.row.summary(tags[m.row.model.ID])
		summary.Capability = decodeCapability(m.capabilities)
		summary.VersionCount = m.versions
		if m.row.model.PublishedRevisionID == "" || summary.Capability.Static == domain.CapabilityUnavailable {
			summary.PreviewUnavailableReason = previewUnavailableReason
		}
		out = append(out, summary)
	}
	return out, nil
}
