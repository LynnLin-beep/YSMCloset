package sqlite

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// modelRepo 覆盖目录、检索与分面。可见性 SQL 只经 visibility.go 组装。
//
// noGroupHead 是物化组头读路径的**反向**开关（设计稿 §14.2、`YSMCLOSET_GROUP_HEAD=0`）：
// 物化是默认路径，零值 = 用物化。反向布尔与 domain.SearchSpec.Ungrouped / app.Config.CacheDisabled
// 同一裁决——任何忘记赋值的构造点都退回"生产默认"，而不是静默换掉检索口径。
type modelRepo struct {
	q           querier
	noGroupHead bool
	// smallHCap 是第一轮（"小 H"判定）结构分支的读行预算（0 ⇒ 默认 8192）。
	//
	// 它只是"要不要去问总组数"的分界线，不是容量上限：8192 个组的逐组补正约 160 ms，
	// 低于任何规模上的现算代价，所以"H ≤ 8192 行"时可以无条件走快路径、省掉那次计数查询。
	// 只有测试会把它调小——两阶段（截断 → 放大预算 → 按比例收口）那条路径在 8,192 行
	// 的门槛上没法用真实数据覆盖，调小之后几行数据就能跑到。
	smallHCap int
	// headFallback 指向 DB 上的"退回现算"计数器（nil ⇒ 不计数，用例里的裸 repo）。
	headFallback *atomic.Int64
	// groupHeadRatio 是"需要补正的组占总组数"的比例阈值（百分比；0 ⇒ 默认 50）。
	// 来自 DB.SetGroupHeadRatio（wire 读 YSMCLOSET_GROUP_HEAD_RATIO），见 correctionRatioPercent()。
	groupHeadRatio int
}

// previewUnavailableReason 是详情/列表里"可读但无预览"的稳定原因码（设计稿 §7.2）。
const previewUnavailableReason = "PREVIEW_UNAVAILABLE"

// modelColumns 是 domain.Model 的列。
//
// 所有**表达式**列都带显式别名：同一份列清单也会被投影进派生表（检索收敛、
// 计数、分面），再由外层按列名引用（见 modelRowColumns 与 search.go 的 visibleSetSQL）。
const modelColumns = `m.id, m.source_id, m.display_name, m.search_key, m.state,
	COALESCE(m.published_revision_id, '') AS published_revision_id,
	COALESCE(m.candidate_revision_id, '') AS candidate_revision_id,
	m.row_version, m.created_at, m.updated_at`

// modelGroupsJoin 是 modelRowColumns 依赖的组连接。
//
// 组连接必须是 LEFT：未分组（group_id IS NULL，回填之前的暂态）的模型仍然要出现在
// 所有读路径上——分组只是展示收敛层，不能变成新的可见性门槛（ADR 0003 §2）。
const modelGroupsJoin = ` LEFT JOIN model_groups g ON g.id = m.group_id`

// modelRowColumns 是 models 行 + 版本/组/备注列（列表、详情、版本查询、成员共用）。
//
// 与 MariaDB 版的 modelRowColumns 同行数、同顺序（方言只有拼接写法）：
// MariaDB 用 CONCAT('model:', m.id)，SQLite 用 'model:' || m.id（NULL 传播规则相同，
// 而 m.id 是主键非 NULL，所以两者结果一致）。
//
// 与 scanModelRow 的 dest 顺序一一对应：改这里必须同时改那个函数。
const modelRowColumns = modelColumns + `,
	m.version_label, m.version_sort, m.notes,
	COALESCE(g.group_key, 'model:' || m.id) AS group_key,
	COALESCE(g.title, m.display_name) AS group_title`

func scanModel(s scanner) (domain.Model, error) {
	var (
		m                domain.Model
		created, updated int64
	)
	if err := s.Scan(&m.ID, &m.SourceID, &m.DisplayName, &m.SearchKey, &m.State,
		&m.PublishedRevisionID, &m.CandidateRevisionID, &m.RowVersion, &created, &updated); err != nil {
		return domain.Model{}, err
	}
	m.CreatedAt = fromMicro(created)
	m.UpdatedAt = fromMicro(updated)
	return m, nil
}

// modelRow 是 modelRowColumns 的扫描结果：模型行连同组归属、版本号与备注。
type modelRow struct {
	model        domain.Model
	versionLabel string
	versionSort  int64
	notes        string
	groupKey     string
	groupTitle   string
}

// scanModelRow 扫描 modelRowColumns；extra 是紧随其后的附加列（能力 JSON、状态等）。
func scanModelRow(s scanner, extra ...any) (*modelRow, error) {
	var (
		row              modelRow
		created, updated int64
	)
	dests := []any{
		&row.model.ID, &row.model.SourceID, &row.model.DisplayName, &row.model.SearchKey, &row.model.State,
		&row.model.PublishedRevisionID, &row.model.CandidateRevisionID, &row.model.RowVersion,
		&created, &updated,
		&row.versionLabel, &row.versionSort, &row.notes, &row.groupKey, &row.groupTitle,
	}
	if err := s.Scan(append(dests, extra...)...); err != nil {
		return nil, err
	}
	row.model.CreatedAt = fromMicro(created)
	row.model.UpdatedAt = fromMicro(updated)
	return &row, nil
}

// summary 把模型行转成 ModelSummary 的公共字段（调用方再补标签、能力与版本数）。
func (r *modelRow) summary(tags []domain.Tag) domain.ModelSummary {
	return domain.ModelSummary{
		ID:           r.model.ID,
		DisplayName:  r.model.DisplayName,
		State:        r.model.State,
		RowVersion:   r.model.RowVersion,
		UpdatedAt:    r.model.UpdatedAt,
		Tags:         tags,
		GroupKey:     r.groupKey,
		GroupTitle:   r.groupTitle,
		VersionLabel: r.versionLabel,
		VersionSort:  r.versionSort,
		Notes:        r.notes,
	}
}

// nullableID 把空 ID 写成 NULL（外键列不接受空串）。
func nullableID[T ~string](id T) any {
	if id == "" {
		return nil
	}
	return string(id)
}

// Get 按 ID 取模型（不做可见性判定；调用方必须自行授权）。
func (r *modelRepo) Get(ctx context.Context, id domain.ModelID) (*domain.Model, error) {
	m, err := scanModel(r.q.QueryRowContext(ctx, `SELECT `+modelColumns+` FROM models m WHERE m.id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model by id: %w", err)
	}
	return &m, nil
}

// Create 建立模型；同一 source 已有模型时返回 created=false（不修改既有行）。
//
// 契约缺口：端口只返回 bool，不返回既有模型 ID。同一来源重复登记时调用方无法
// 从返回值拿到模型 ID，只能判定"已存在"。见交付说明中的缺口清单。
func (r *modelRepo) Create(ctx context.Context, m domain.Model) (bool, error) {
	if m.ID == "" {
		return false, fmt.Errorf("sqlite: model id is required")
	}
	if !validModelState(m.State) {
		return false, domain.NewValidation(domain.FieldError{Field: "state", Reason: "unknown model state"})
	}
	rowVersion := m.RowVersion
	if rowVersion <= 0 {
		rowVersion = 1
	}
	res, err := r.q.ExecContext(ctx,
		`INSERT INTO models (id, source_id, display_name, search_key, state,
		                     published_revision_id, candidate_revision_id, row_version, created_at, updated_at,
		                     is_group_head, group_version_count)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1)
		 ON CONFLICT (source_id) DO NOTHING`,
		m.ID, m.SourceID, m.DisplayName, m.SearchKey, string(m.State),
		nullableID(m.PublishedRevisionID), nullableID(m.CandidateRevisionID),
		rowVersion, micro(m.CreatedAt), micro(m.UpdatedAt))
	if err != nil {
		return false, fmt.Errorf("sqlite: create model %s: %w", m.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: create model %s: %w", m.ID, err)
	}
	return n > 0, nil
}

// PatchMetadata 更新显示名与普通标签，返回新 row_version。
//
// 版本判定与写入在同一事务内：期望版本不符返回 domain.ErrPreconditionFailed（对外 412）。
// 受控标签（受限标签 / 年龄分级）是否可改由 catalog 用例判定——审核批准需要写入
// 年龄分级，这条路径同样经过本方法，所以这里不做策略判定（见交付说明）。
func (r *modelRepo) PatchMetadata(ctx context.Context, id domain.ModelID, expected int64, patch domain.MetadataPatch, now time.Time) (int64, error) {
	// 物化组头（设计稿 §14.1 第 2 条）：updated_at 参与「同 version_sort 谁赢」的平局判定，
	// 改它可能翻转本组代表版本（§9.2：改备注会动列表顺序）。先记组，UPDATE 之后就查不到了。
	groupID, err := modelGroupID(ctx, r.q, id)
	if err != nil {
		return 0, err
	}
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET row_version = row_version + 1, updated_at = ? WHERE id = ? AND row_version = ?`,
		micro(now), id, expected)
	if err != nil {
		return 0, fmt.Errorf("sqlite: patch model %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: patch model %s: %w", id, err)
	}
	if affected == 0 {
		return 0, r.classifyModelWrite(ctx, id)
	}

	if patch.DisplayName != nil {
		if _, err := r.q.ExecContext(ctx,
			`UPDATE models SET display_name = ? WHERE id = ?`, *patch.DisplayName, id); err != nil {
			return 0, fmt.Errorf("sqlite: patch display name: %w", err)
		}
	}
	// 备注三态由 *string 表达（ADR 0003 §5）：nil 表示"不改"——若写成 string，
	// PATCH 不带 notes 时会把已有备注抹掉。"" 清空、非空覆盖。
	if patch.Notes != nil {
		if _, err := r.q.ExecContext(ctx,
			`UPDATE models SET notes = ? WHERE id = ?`, *patch.Notes, id); err != nil {
			return 0, fmt.Errorf("sqlite: patch notes: %w", err)
		}
	}
	for _, tagID := range patch.AddTags {
		if _, err := r.q.ExecContext(ctx,
			`INSERT INTO model_tags (model_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			id, tagID); err != nil {
			return 0, fmt.Errorf("sqlite: patch add tag %s: %w", tagID, err)
		}
	}
	for _, tagID := range patch.RemoveTags {
		if _, err := r.q.ExecContext(ctx,
			`DELETE FROM model_tags WHERE model_id = ? AND tag_id = ?`, id, tagID); err != nil {
			return 0, fmt.Errorf("sqlite: patch remove tag %s: %w", tagID, err)
		}
	}
	// 目录变更（显示名或标签）会让旧游标失效：与写入同事务递增 catalog_epoch。
	if err := bumpEpoch(ctx, r.q, keyCatalogEpoch); err != nil {
		return 0, err
	}
	// 时间戳已变：重算本组的头与计数（同一事务，失败即整体回滚）。
	if err := refreshGroupHeads(ctx, r.q, []string{groupID}); err != nil {
		return 0, err
	}
	return r.modelRowVersion(ctx, id)
}

// classifyModelWrite 区分"模型不存在"与"版本冲突"：先 404 后 412。
func (r *modelRepo) classifyModelWrite(ctx context.Context, id domain.ModelID) error {
	var n int
	if err := r.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM models WHERE id = ?`, id).Scan(&n); err != nil {
		return fmt.Errorf("sqlite: classify model write: %w", err)
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return domain.ErrPreconditionFailed
}

func (r *modelRepo) modelRowVersion(ctx context.Context, id domain.ModelID) (int64, error) {
	var v int64
	if err := r.q.QueryRowContext(ctx, `SELECT row_version FROM models WHERE id = ?`, id).Scan(&v); err != nil {
		if errNotFound(err) {
			return 0, domain.ErrNotFound
		}
		return 0, fmt.Errorf("sqlite: model row_version: %w", err)
	}
	return v, nil
}

// UpdateSearchKey 重算检索键（NFKC + casefold + 空白归一的产物由 internal/search 提供）。
//
// models_fts 由 migrations/0002 的触发器同步，这里不需要额外维护。
func (r *modelRepo) UpdateSearchKey(ctx context.Context, id domain.ModelID, searchKey string) error {
	res, err := r.q.ExecContext(ctx, `UPDATE models SET search_key = ? WHERE id = ?`, searchKey, id)
	if err != nil {
		return fmt.Errorf("sqlite: update search key: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	// 检索键变化会改变关键词命中集合，同样递增目录代次。
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

// SetState 更新状态与已发布/候选版本指针。
//
// row_version 与 catalog_epoch 在同一事务内递增：状态变化改变可见集合，
// 旧游标必须失效（设计稿 §4.1 稳定排序 + 代次）。
func (r *modelRepo) SetState(ctx context.Context, id domain.ModelID, state domain.ModelState, published, candidate *domain.RevisionID, now time.Time) error {
	if !validModelState(state) {
		return domain.NewValidation(domain.FieldError{Field: "state", Reason: "unknown model state"})
	}
	// 与 PatchMetadata 同一条理由：updated_at 变化会改平局胜负，先记组再写。
	groupID, err := modelGroupID(ctx, r.q, id)
	if err != nil {
		return err
	}
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET state = ?, published_revision_id = ?, candidate_revision_id = ?,
		                   row_version = row_version + 1, updated_at = ?
		 WHERE id = ?`,
		string(state), nullableIDPtr(published), nullableIDPtr(candidate), micro(now), id)
	if err != nil {
		return fmt.Errorf("sqlite: set model state %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	if err := refreshGroupHeads(ctx, r.q, []string{groupID}); err != nil {
		return err
	}
	return bumpEpoch(ctx, r.q, keyCatalogEpoch)
}

// AssignGroup 写入自动分组的归属（ingest 与历史回填调用；ADR 0003 §3、§9）。
//
// 语义与 MariaDB 版逐条一致（只有拼接/占位符方言不同），判定顺序也一致：
//
//		读 group_locked（缺行 ⇒ ErrNotFound）→ 负 versionSort 校验 → 按 (空组键, locked) 分派
//
//	  - groupKey 为空 + 未锁定 ⇒ **解除归属**：group_id = NULL、version_label 清空、
//	    version_sort = 0。为什么不是"什么都不做"：模型改名后版本词元可能消失
//	    （`X_1.0` → `X`），此时若保留旧 group_id 与旧版本号，列表会继续显示已经不对的版本徽标。
//	  - groupKey 为空 + 锁定 ⇒ **完全不动**（比"只更新版本号"更严格，与 T3 同一裁决）：
//	    空组键意味着"调用方没有依据"，不该用它清掉人工成员的版本号。
//	  - groupKey 非空但版本词元消失（`模型.ysm` → 组键 `模型`）：**保留在组内**，只把版本号
//	    置空——它是"未标版本"的成员，不是独立模型。调用方传空的 versionLabel/versionSort 即可。
//	  - groupKey 非空 + 锁定 ⇒ 只更新版本号，**不覆盖 group_id、且完全不碰组表**（见下条）。
//	  - **锁定行不产生任何自动组**：锁定则只 `UPDATE version_label/version_sort` 后返回，
//	    **不调用 Ensure**。为什么（T5 回填暴露的坏状态）：Ensure 是写归属之前的无条件步骤，
//	    若先 Ensure 再靠 `CASE WHEN group_locked = 1` 保住 group_id，回填/重扫会给每个锁定模型
//	    留下一个**0 成员的自动组**——组表被垃圾灌满、管理端组列表出现空条目，而"锁定"的语义
//	    恰恰是"别自动动它"。锁定行的问题只能由人（管理端 AssignMembers/SplitGroup）解决。
//	  - versionSort 必须 ≥ 0：负值会让收敛 SQL 的打包键（`INT64_MAX - version_sort`）溢出。
//	    MariaDB 报 ERROR 1690 使整条检索失败；SQLite 会静默算出一个没有意义的排序键（更糟：
//	    不报错但收敛结果错）。两边都在写库前拒绝；这条校验对锁定行同样生效
//	    （version_sort 参与收敛，与归属无关），位置也与 MariaDB 相同（读完锁定标记之后）。
//	  - 组由 Ensure 幂等建立（标题只在首次出现时生效，人工改名后 manual=1 保留）。
//
// 有意不动 row_version 与 updated_at：分组是派生信息，不是编辑。若这里递增 row_version，
// 正在编辑该模型的客户端会莫名收到 412；若改 updated_at，"代表版本"竞选与游标排序会
// 因为一次重扫而整体漂移（ADR 0003 §9：代表版本由版本号决定，与发布时间无关）。
func (r *modelRepo) AssignGroup(ctx context.Context, modelID domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error {
	// 先读锁定标记：它决定后面每个分支的走法（锁定行绝不 Ensure），也顺带把
	// "缺行 ⇒ ErrNotFound" 提到最前面（与 MariaDB 的顺序**逐条一致**，见
	// internal/persistence/mariadb/models.go 的 AssignGroup）。
	oldGroup, locked, err := r.groupInfo(ctx, modelID)
	if err != nil {
		return err
	}
	if versionSort < 0 {
		return domain.NewValidation(domain.FieldError{Field: "versionSort", Reason: "must not be negative"})
	}
	if strings.TrimSpace(groupKey) == "" {
		// 空组键：锁定行**完全不动**，未锁定行解除归属（MariaDB 同一条裁决）。
		// 这里比"只更新版本号"更严格，是因为空组键意味着"调用方没有依据"，
		// 不该用它清掉人工成员的版本号；而非空组键至少是"这个文件现在叫这个名字"。
		if locked {
			return nil
		}
		if err := r.detachGroup(ctx, modelID); err != nil {
			return err
		}
		// 旧组少了一个成员：头与计数都要重算（本行自己已在 detach 里写成 ungrouped 的 1/1）。
		return refreshGroupHeads(ctx, r.q, []string{oldGroup})
	}
	if locked {
		// 人工归属：只跟版本号，且**不 Ensure**（不给锁定模型造 0 成员的自动组）。
		if err := r.updateVersionOnly(ctx, modelID, versionLabel, versionSort); err != nil {
			return err
		}
		// version_sort 变了：同组内代表版本可能换人（§14.1 第 1 条）。
		return refreshGroupHeads(ctx, r.q, []string{oldGroup})
	}
	if strings.TrimSpace(title) == "" {
		// 标题缺省取组键：列表上至少要有可读的组标题，而不是空串。
		title = groupKey
	}
	group, err := (&groupRepo{q: r.q}).Ensure(ctx, groupKey, title, now)
	if err != nil {
		return err
	}
	// CASE 保留为**并发防御**（与 MariaDB 同一理由）：若这一行在"读 group_locked"与
	// 这次 UPDATE 之间被人工锁定（AssignMembers 与回填并发），归属仍然不被覆盖。
	res, err := r.q.ExecContext(ctx,
		`UPDATE models
		    SET version_label = ?, version_sort = ?,
		        group_id = CASE WHEN group_locked = 1 THEN group_id ELSE ? END
		  WHERE id = ?`,
		versionLabel, versionSort, string(group.ID), modelID)
	if err != nil {
		return fmt.Errorf("sqlite: assign group to %s: %w", modelID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return domain.ErrNotFound
	}
	// 旧组（可能为空 = 原本未分组）与新组都要重算：这是"加版本"的完整代价，
	// 也是 §14.3 说的"每次组变化多 2 次小 UPDATE"。
	return refreshGroupHeads(ctx, r.q, []string{oldGroup, string(group.ID)})
}

// groupInfo 读该行的归属与人工锁定标记；行不存在返回 domain.ErrNotFound。
//
// 两个值一次读出（而不是两次点查）：AssignGroup 的每个分支都要用组键决定"哪一组要重算"，
// 而 group_locked 决定走哪个分支。单独一次 SELECT 是"锁定行不建组"这条语义的代价：
// 必须**先**知道锁没锁，才能决定是否 Ensure。回填是分批的（每批 500），多一次主键点查
// 远小于一次多余的组插入。
func (r *modelRepo) groupInfo(ctx context.Context, modelID domain.ModelID) (string, bool, error) {
	var (
		gid    string
		locked int
	)
	if err := r.q.QueryRowContext(ctx,
		`SELECT COALESCE(group_id, ''), group_locked FROM models WHERE id = ?`, modelID).Scan(&gid, &locked); err != nil {
		if errNotFound(err) {
			return "", false, domain.ErrNotFound
		}
		return "", false, fmt.Errorf("sqlite: read group of %s: %w", modelID, err)
	}
	return gid, locked != 0, nil
}

// updateVersionOnly 只写版本号，用于人工锁定（group_locked=1）的行：归属与组表都不动。
func (r *modelRepo) updateVersionOnly(ctx context.Context, modelID domain.ModelID, versionLabel string, versionSort int64) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET version_label = ?, version_sort = ? WHERE id = ?`,
		versionLabel, versionSort, modelID)
	if err != nil {
		return fmt.Errorf("sqlite: update version of locked model %s: %w", modelID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		// 只在并发删除时可达（上面刚读到这一行）；与 MariaDB 的同类判定一致。
		return domain.ErrNotFound
	}
	return nil
}

// detachGroup 把模型退回"未分组"并清空版本号；**group_locked=1 的行完全不动**。
//
// 为什么要 `AND group_locked = 0`：人工并入（`AssignMembers(..., locked=true)`）的结果
// 不能被一次自动重扫抹掉。若锁定的行也被解除，就会出现两个坏状态：人工合并被撤销；
// 以及"锁定但未分组、却带版本徽标"的怪行——下次非空组键时 `CASE WHEN group_locked=1`
// 会把 group_id 保持为 NULL，却把 version_label 写进去。
//
// 0 行命中可能是"这一行被锁定"（本函数语义上的无操作）或"行不存在"：两者必须区分，
// 前者返回 nil（不是错误，也不是 PreconditionFailed）。
//
// 与 MariaDB 版的关系：**这条 detach 本身没有方言差异**——两边的 UPDATE 与 0 行时的
// COUNT 兜底逐字相同，而且都不依赖驱动的 ClientFoundRows：锁定行在 `group_locked = 0`
// 条件下匹配数为 0，SQLite 的"变更行数"与 MariaDB 的"匹配行数"在这一句上给出同样的 0，
// 于是两边都靠 COUNT 区分"被锁定"（行存在 → nil）与"不存在"（ErrNotFound）。
// 真正依赖 ClientFoundRows 的是**锁定分支**的同值 UPDATE（MariaDB 的
// `UPDATE models SET version_label = ?, version_sort = ? WHERE id = ?`）：缺了它，
// 回填重复扫同一批时"值没变"会返回 0 行并被误判成 ErrNotFound；SQLite 的同值 UPDATE
// 仍计入变更，所以那一支在 SQLite 侧不需要额外兜底（见 updateVersionOnly）。
func (r *modelRepo) detachGroup(ctx context.Context, modelID domain.ModelID) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE models SET group_id = NULL, version_label = '', version_sort = 0,
		                   is_group_head = 1, group_version_count = 1
		  WHERE id = ? AND group_locked = 0`, modelID)
	if err != nil {
		return fmt.Errorf("sqlite: detach group from %s: %w", modelID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		var exists int
		if qerr := r.q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM models WHERE id = ?`, modelID).Scan(&exists); qerr != nil {
			return fmt.Errorf("sqlite: detach group from %s: classify: %w", modelID, qerr)
		}
		if exists == 0 {
			return domain.ErrNotFound
		}
	}
	return nil
}

// Versions 返回同组内**当前主体可见**的版本，按版本号降序（ADR 0003 §4）。
//
// 可见性过滤先于收敛：被 ACL 挡掉的版本不出现（与详情一致：不可见 = 不存在）。
// 组按 modelID 自己推断，不信任调用方传入的 group_id（未分组时组就是该模型自身），
// 且**推断本身也走同一份可见性谓词**：目标版本不可见时返回空列表，而不是把它所在组的
// 其它可见版本列出来（"不可见 = 不存在"，ADR 0003 §4）。404 的判定仍属于用例层。
//
// 组键比较两边都用 groupKeyExpr：SQLite 的字符串比较是 BINARY（逐字节），
// MariaDB 用 utf8mb4_bin；两者对同一组键给出同样的相等判定。
func (r *modelRepo) Versions(ctx context.Context, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	clause, args := visibleClause(vis)
	targetClause, targetArgs := visibleClause(vis)
	args = append(args, targetArgs...)
	args = append(args, string(modelID))

	rows, err := r.q.QueryContext(ctx,
		`SELECT m.id, m.version_label, m.version_sort, m.state, m.notes,
		        COALESCE(m.published_revision_id, ''), COALESCE(pr.capabilities, '{}')
		   FROM models m
		   JOIN sources s ON s.id = m.source_id
		   LEFT JOIN model_revisions pr ON pr.id = m.published_revision_id
		  WHERE `+clause+`
		    AND `+groupKeyExpr+` = (
		        SELECT `+groupKeyExpr+visibleFrom+` WHERE `+targetClause+` AND m.id = ?)
		  ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: model versions: %w", err)
	}
	defer rows.Close()

	out := []domain.ModelVersion{}
	for rows.Next() {
		var (
			version   domain.ModelVersion
			notes     string
			published string
			caps      string
		)
		if err := rows.Scan(&version.ModelID, &version.VersionLabel, &version.VersionSort,
			&version.State, &notes, &published, &caps); err != nil {
			return nil, fmt.Errorf("sqlite: scan model version: %w", err)
		}
		version.Notes = notes
		version.Capability = decodeCapability(caps)
		version.IsCurrent = version.ModelID == modelID
		if published == "" || version.Capability.Static == domain.CapabilityUnavailable {
			version.PreviewUnavailableReason = previewUnavailableReason
		}
		out = append(out, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate model versions: %w", err)
	}
	return out, nil
}

// countGroupVersions 统计同组内**当前主体可见**的版本数；未分组（groupID 为空）时是 1。
//
// 口径与检索收敛的 version_count 一致：被 ACL 挡掉的版本不计数，否则"共 N 个版本"的
// 徽标会与版本列表长度互相矛盾（ADR 0003 §3）。
func (r *modelRepo) countGroupVersions(ctx context.Context, vis domain.VisibilityFilter, groupID string) (int, error) {
	if groupID == "" {
		return 1, nil
	}
	clause, args := visibleClause(vis)
	args = append(args, groupID)
	var n int
	if err := r.q.QueryRowContext(ctx,
		`SELECT COUNT(*)`+visibleFrom+` WHERE `+clause+` AND m.group_id = ?`, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("sqlite: count group versions: %w", err)
	}
	return n, nil
}

// nullableIDPtr 把 *RevisionID 写成 NULL/字符串。
func nullableIDPtr(id *domain.RevisionID) any {
	if id == nil || *id == "" {
		return nil
	}
	return string(*id)
}

// TagsForModel 返回模型的标签（按类型、规范名排序），不做可见性判定。
func (r *modelRepo) TagsForModel(ctx context.Context, id domain.ModelID) ([]domain.Tag, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT t.id, t.type, t.name, t.canonical
		 FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		 WHERE mt.model_id = ?
		 ORDER BY t.type ASC, t.canonical ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("sqlite: tags for model: %w", err)
	}
	return collectTags(rows)
}

// CountVisibleWithTag 统计可见集合内引用某标签的模型数（策略影响面展示用）。
func (r *modelRepo) CountVisibleWithTag(ctx context.Context, vis domain.VisibilityFilter, tagID domain.TagID) (int, error) {
	clause, args := visibleClause(vis)
	args = append(args, string(tagID))
	var n int
	err := r.q.QueryRowContext(ctx,
		`SELECT COUNT(*)`+visibleFrom+`
		 JOIN model_tags cmt ON cmt.model_id = m.id
		 WHERE `+clause+` AND cmt.tag_id = ?`, args...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("sqlite: count visible with tag: %w", err)
	}
	return n, nil
}

// Detail 返回当前可见的模型详情；不可见与不存在统一 domain.ErrNotFound。
//
// 组字段（groupKey/groupTitle/versionLabel/versionSort/notes/versionCount）与
// 所属组（detail.Group）在这里填好（与 MariaDB 版一致）：详情按版本取，但 UI 需要
// 知道"这是哪个模型的哪个版本"。同组**可见**版本列表（detail.Versions）由用例层填充
// ——那是第二次查询，不属于详情仓储。
func (r *modelRepo) Detail(ctx context.Context, vis domain.VisibilityFilter, id domain.ModelID) (*domain.ModelDetail, error) {
	clause, args := visibleClause(vis)
	args = append(args, string(id))

	var (
		sourceStatus domain.SourceStatus
		groupID      string
	)
	row, err := scanModelRow(r.q.QueryRowContext(ctx,
		`SELECT `+modelRowColumns+`, s.status, COALESCE(m.group_id, '')`+visibleFrom+modelGroupsJoin+`
		 WHERE `+clause+` AND m.id = ?`, args...), &sourceStatus, &groupID)
	if err != nil {
		if errNotFound(err) {
			// 不存在与不可见对外一致（设计稿 §4.2 防泄漏）。
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model detail: %w", err)
	}

	tags, err := r.TagsForModel(ctx, id)
	if err != nil {
		return nil, err
	}

	detail := &domain.ModelDetail{
		ModelSummary: row.summary(tags),
		SourceID:     row.model.SourceID,
		SourceStatus: sourceStatus,
	}
	// 版本数按"同组可见版本"计（与列表徽标同口径）；未分组时就是它自己。
	if detail.VersionCount, err = r.countGroupVersions(ctx, vis, groupID); err != nil {
		return nil, err
	}
	if groupID != "" {
		group, err := (&groupRepo{q: r.q}).Get(ctx, domain.ModelGroupID(groupID))
		if err != nil {
			return nil, err
		}
		detail.Group = group
	}

	if row.model.PublishedRevisionID != "" {
		summary, err := loadRevisionSummary(ctx, r.q, row.model.PublishedRevisionID)
		if err != nil {
			return nil, err
		}
		detail.Published = &summary
		detail.Capability = summary.Capability
		detail.FormatFamily = summary.FormatFamily
		detail.FormatVersion = summary.FormatVersion
		detail.Diagnostics = summary.Diagnostics
	}
	if row.model.CandidateRevisionID != "" && row.model.CandidateRevisionID != row.model.PublishedRevisionID {
		summary, err := loadRevisionSummary(ctx, r.q, row.model.CandidateRevisionID)
		if err != nil {
			return nil, err
		}
		detail.Candidate = &summary
	}
	if detail.Published == nil || detail.Capability.Static == domain.CapabilityUnavailable {
		detail.PreviewUnavailableReason = previewUnavailableReason
	}
	return detail, nil
}

// ListPending 返回待审队列。
//
// 脱敏口径（设计稿 §4.2）：待审资产不在公开可见集合内，管理员只有在满足该模型
// 全部受限标签的组要求时才可看到元数据；否则只返回不透明 revision/model ID 与状态。
// 因此这里用的是"受限标签谓词"，而不是完整的 visibleClause。
func (r *modelRepo) ListPending(ctx context.Context, vis domain.VisibilityFilter, after *domain.CursorPosition, limit int) ([]domain.ReviewItem, error) {
	tagOK, args := restrictedClause(vis)

	query := `SELECT m.id, m.state, COALESCE(m.candidate_revision_id, ''), m.display_name, m.updated_at,
	                 COALESCE(r.created_at, m.updated_at),
	                 COALESCE(r.format_family, ''), COALESCE(r.capabilities, '{}'), COALESCE(r.diagnostics, '[]'),
	                 (` + tagOK + `) AS tag_ok
	          ` + visibleFrom + `
	          LEFT JOIN model_revisions r ON r.id = m.candidate_revision_id
	          WHERE m.state = ?`
	args = append(args, string(domain.ModelPendingReview))

	if after != nil {
		query += ` AND (m.updated_at < ? OR (m.updated_at = ? AND m.id > ?))`
		args = append(args, after.UpdatedAtMicro, after.UpdatedAtMicro, string(after.ModelID))
	}
	query += ` ORDER BY m.updated_at DESC, m.id ASC LIMIT ?`
	args = append(args, normalizeLimit(limit))

	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list pending reviews: %w", err)
	}
	defer rows.Close()

	out := []domain.ReviewItem{}
	for rows.Next() {
		var (
			item                domain.ReviewItem
			candidate           string
			displayName         string
			updated, submitted  int64
			family, caps, diags string
			tagOKFlag           int
		)
		if err := rows.Scan(&item.ModelID, &item.State, &candidate, &displayName, &updated, &submitted,
			&family, &caps, &diags, &tagOKFlag); err != nil {
			return nil, fmt.Errorf("sqlite: scan review item: %w", err)
		}
		item.RevisionID = domain.RevisionID(candidate)
		item.SubmittedAt = fromMicro(submitted)
		item.UpdatedAt = fromMicro(updated)
		if tagOKFlag != 0 {
			item.DisplayName = displayName
			item.FormatFamily = family
			item.Capability = decodeCapability(caps)
			item.Diagnostics = decodeDiagnostics(diags)
			item.Redacted = false
		} else {
			// 脱敏：不返回名称、格式、能力与诊断，避免借管理面枚举隐藏资产。
			item.DisplayName = ""
			item.FormatFamily = ""
			item.Capability = domain.CapabilitySet{}
			item.Diagnostics = nil
			item.Redacted = true
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate review items: %w", err)
	}
	return out, nil
}

// tagCounts 是分面/联想共用的计数辅助：把标签类型过滤后的计数结果转成 domain.FacetCount。
func (r *modelRepo) tagCounts(ctx context.Context, query string, args []any, limit int) ([]domain.FacetCount, error) {
	args = append(args, normalizeLimit(limit))
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: tag counts: %w", err)
	}
	defer rows.Close()
	out := []domain.FacetCount{}
	for rows.Next() {
		var (
			c domain.FacetCount
			n int
		)
		if err := rows.Scan(&c.TagID, &c.Type, &c.Name, &n); err != nil {
			return nil, fmt.Errorf("sqlite: scan tag count: %w", err)
		}
		c.Count = n
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate tag counts: %w", err)
	}
	return out, nil
}

// validModelState 报告模型状态是否为已知值（domain 侧未提供该方法）。
func validModelState(s domain.ModelState) bool {
	switch s {
	case domain.ModelPendingReview, domain.ModelPublished, domain.ModelRejected, domain.ModelUnavailable:
		return true
	}
	return false
}

// BySource 按来源查找模型。扫描/ingest 需要「同来源已登记则复用原模型 ID」，
// 而 Create 的 ON CONFLICT DO NOTHING 不返回既有行，故单独提供。
func (r *modelRepo) BySource(ctx context.Context, sourceID domain.SourceID) (*domain.Model, error) {
	m, err := scanModel(r.q.QueryRowContext(ctx, `SELECT `+modelColumns+` FROM models m WHERE m.source_id = ?`, sourceID))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: model by source: %w", err)
	}
	return &m, nil
}
