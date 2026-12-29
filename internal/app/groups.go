package app

// 模型组管理用例（ADR 0003 §5.1/§9、设计稿 §5.1/§5.3/§10）。
//
// 权限与错误口径（裁决 2/3/4）：
//   - 组操作要求编辑者及以上，否则 domain.ErrForbidden（403）；
//   - 组不存在、或组内成员对主体**全不可见** → domain.ErrNotFound（404，不泄露存在性）；
//   - 并入后组内出现相同 version_label → 与**可见**成员重复时 domain.ErrDuplicateVersion
//     （对外 409 DUPLICATE_VERSION）；只与**不可见**成员重复时通用 domain.ErrConflict
//     （对外 409 CONFLICT，不透露冲突标签，见 rejectDuplicateVersionLabels）；
//   - 人工并入/拆出一律写 models.group_locked=1，此后 ingest 的自动分组不再改归属。
//
// 组只做展示收敛与选择入口，永不下放权限：这里所有"能不能做"的判定都基于
// 按模型（版本）粒度的可见性，组本身不提供任何额外读取能力。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	// maxGroupTitleRunes 是组标题长度上限。
	//
	// 与显示名同量级（catalog.MaxDisplayNameRunes = 200）；不能直接复用那个常量——
	// catalog 依赖本包，反向 import 会成环。
	maxGroupTitleRunes = 200
	// splitTitleSuffix 是拆出新组的标题后缀（裁决：保留"（拆分）"）。
	//
	// 这是**用户可见的中文**，不是内部标识：它直接显示在组标题里。
	// 为了 i18n（当前界面语言只有中文），文案硬编码在这里可以接受；但一旦引入多语言，
	// 这里必须换成可翻译的文案键——它是产品文案，不是协议常量（不参与任何比较、
	// 也不被解析回语义）。组**键**另带随机后缀，不依赖这个字符串的唯一性。
	splitTitleSuffix = "（拆分）"
	// maxSplitGroupKeyBase 是拆出新组时沿用原组键的上限。
	//
	// model_groups.group_key 是 VARCHAR(255)；新组键还要再拼后缀与随机段，
	// 留出余量避免超长写入失败（适配器不做截断）。
	maxSplitGroupKeyBase = 200
)

// ListGroups 返回全部组（仅管理员）。
//
// 为什么限定管理员而不是编辑者：GroupRepo.List 是管理端全量视图，
// **不做可见性收敛**（MemberCount 是全部成员数）。编辑者若拿到它，就能看到自己
// 无权读取的模型所在组的标题与成员数，等于用组统计绕开 ACL——这与
// 「组永不扩大可见范围」（设计稿 §2.1）直接冲突。编辑者需要组信息时从详情页拿
// （详情已按可见性收敛）。
//
// 空组口径：GroupRepo.List 只返回**至少有一个成员**的组，所以拆分把成员全部移走后，
// 原组**不会**出现在这里（`ysmcloset groups list` 也看不到它），但它的行仍在库里（没有删除组
// 的命令），仍可按 id 用 GroupRepo.Get 取到（memberCount=0）。隐藏它是因为管理端列表
// 不该被空壳灌满；保留行是因为"没有引用就删数据"不是读取路径该做的决定。
func (a *App) ListGroups(ctx context.Context, p domain.Principal) ([]domain.ModelGroup, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out []domain.ModelGroup
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		groups, err := tx.Groups().List(ctx)
		if err != nil {
			return err
		}
		out = groups
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MergeGroup 把模型并入目标组（编辑者及以上）。
//
// 校验顺序：403（角色）→ 422（数量上限）→ 404（组不可见）→ 404（目标模型不可见）
// → 409（同组重复版本号）→ 写入。先全部判定再写，避免"写一半才发现冲突"。
func (a *App) MergeGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error {
	if !p.IsEditor() {
		return domain.ErrForbidden
	}
	// 空列表是空操作：不建组、不写审计、不碰 group_locked。
	if len(modelIDs) == 0 {
		return nil
	}
	if err := a.checkModelIDSBatch(modelIDs); err != nil {
		return err
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		group, members, err := a.loadVisibleGroup(ctx, tx, p, groupID)
		if err != nil {
			return err
		}
		// 目标模型必须逐个可见：否则可以借"并入"确认某个不可见 ID 是否存在。
		if err := a.requireVisibleModels(ctx, tx, p, modelIDs); err != nil {
			return err
		}
		if err := a.rejectDuplicateVersionLabels(ctx, tx, vis, members, modelIDs); err != nil {
			return err
		}

		now := domain.Time(a.clock.Now())
		// locked=true：这是人工决定，ingest 的自动分组此后不得改动归属（spec §9）。
		if err := tx.Groups().AssignMembers(ctx, group.ID, modelIDs, true, now); err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "group.merge", "group", string(group.ID),
			groupAuditDetail(group.ID, len(modelIDs))); err != nil {
			return err
		}
		// 成员变了 → 列表收敛结果变了，旧游标指向的"代表版本"可能已不是同一行；
		// 递增目录代次让既有游标失效（与 tag.merge / tag.rename 同口径）。
		return tx.Settings().BumpCatalog(ctx, now)
	})
}

// SplitGroup 把指定模型从组里移到一个新组（编辑者及以上）。
//
// 新组标题 = 原组标题 + "（拆分）"（裁决 4），成员同样置 group_locked=1。
// 拆出的目标必须是该组当前成员：不在组内的模型走 MergeGroup，而不是 SplitGroup。
func (a *App) SplitGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error {
	if !p.IsEditor() {
		return domain.ErrForbidden
	}
	// 空列表是空操作：不建新组（否则每次空操作都留下一个空组）。
	if len(modelIDs) == 0 {
		return nil
	}
	if err := a.checkModelIDSBatch(modelIDs); err != nil {
		return err
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		group, members, err := a.loadVisibleGroup(ctx, tx, p, groupID)
		if err != nil {
			return err
		}
		if err := a.requireVisibleModels(ctx, tx, p, modelIDs); err != nil {
			return err
		}
		memberSet := make(map[domain.ModelID]bool, len(members))
		for _, m := range members {
			memberSet[m.ID] = true
		}
		for _, id := range modelIDs {
			if !memberSet[id] {
				// 请求的成员关系不成立：模型存在且可见，只是不属于这个组。
				// 409（资源状态不允许）而不是 404（不存在）——这里没有可泄露的信息。
				return domain.ErrConflict
			}
		}

		now := domain.Time(a.clock.Now())
		newGroup, err := tx.Groups().Ensure(ctx, a.splitGroupKey(group.GroupKey), splitGroupTitle(group.Title), now)
		if err != nil {
			return err
		}
		if err := tx.Groups().AssignMembers(ctx, newGroup.ID, modelIDs, true, now); err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "group.split", "group", string(group.ID),
			fmt.Sprintf("%s split=%s", groupAuditDetail(group.ID, len(modelIDs)), newGroup.ID)); err != nil {
			return err
		}
		return tx.Settings().BumpCatalog(ctx, now)
	})
}

// RenameGroup 改组标题（编辑者及以上）。
//
// 校验顺序：403（角色）→ 404（组不存在/对主体全不可见）→ 422（标题非法），
// 与仓库统一的错误优先级一致：拿不到组时先报 404，而不是先挑标题的毛病。
// 成功即 manual=1（GroupRepo.Rename 负责）：人工命名后自动分组不得再覆盖标题（spec §3.1）。
func (a *App) RenameGroup(ctx context.Context, p domain.Principal, groupID domain.ModelGroupID, title string) error {
	if !p.IsEditor() {
		return domain.ErrForbidden
	}
	// 裁掉首尾空白在**任何判定之前**做：它是入参归一，不是校验（错误信息要针对归一后的值）。
	clean := strings.TrimSpace(title)
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		group, members, err := a.loadVisibleGroup(ctx, tx, p, groupID)
		if err != nil {
			return err
		}
		// 404 之后才判 422：空白/超长标题在"组根本不可见"的请求里不该抢在 404 前面。
		if clean == "" {
			return domain.NewValidation(domain.FieldError{Field: "title", Reason: "must not be blank"})
		}
		if utf8.RuneCountInString(clean) > maxGroupTitleRunes {
			return domain.NewValidation(domain.FieldError{Field: "title", Reason: "too long"})
		}
		now := domain.Time(a.clock.Now())
		if err := tx.Groups().Rename(ctx, group.ID, clean, now); err != nil {
			return err
		}
		// 与 merge/split 同形状：group=<id> models=<n>，另带新标题（rename 的变更内容）。
		detail := fmt.Sprintf("%s title=%s", groupAuditDetail(group.ID, len(members)), clean)
		if err := a.audit(ctx, tx, p, "group.rename", "group", string(group.ID), detail); err != nil {
			return err
		}
		// 标题是列表/详情里的展示字段，变更后旧游标所在的页可能整页换字，递增代次。
		return tx.Settings().BumpCatalog(ctx, now)
	})
}

// loadVisibleGroup 读组并确认它对主体可见，返回组与成员。
//
// "组不存在"与"组内成员对主体全不可见"共用一个错误（domain.ErrNotFound）：
// 两者对外同形，否则可以靠 404/403 的差别判断某个组是否存在。
// 空组成员判定为可见：没有可泄露的内容，且否则新建的空组永远无法被并入。
func (a *App) loadVisibleGroup(ctx context.Context, tx Tx, p domain.Principal, groupID domain.ModelGroupID) (*domain.ModelGroup, []domain.ModelSummary, error) {
	group, err := tx.Groups().Get(ctx, groupID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, domain.ErrNotFound
		}
		return nil, nil, err
	}
	members, err := tx.Groups().Members(ctx, group.ID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, domain.ErrNotFound
		}
		return nil, nil, err
	}
	for _, member := range members {
		m, err := tx.Models().Get(ctx, member.ID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return nil, nil, err
		}
		visible, err := a.authorizer.Visible(ctx, tx, p, m)
		if err != nil {
			return nil, nil, err
		}
		if visible {
			return group, members, nil
		}
	}
	if len(members) > 0 {
		return nil, nil, domain.ErrNotFound
	}
	return group, members, nil
}

// checkModelIDSBatch 限制单次组操作的成员数。
//
// 为什么复用 BulkTagLimit：一条组操作里每个 ID 都要做"存在 + 可见"两次查询，随后
// 还要整组扫描判重复版本号，全部在同一事务内——没有上限时一个请求可以把几万个 ID
// 塞进来，长时间占住写事务（SQLite 单写者下等于全站写入停摆），而合法用法
// （人工挑几个版本）远低于任何合理上限。上限值与批量打标同源，避免再造一个配置项。
func (a *App) checkModelIDSBatch(modelIDs []domain.ModelID) error {
	if len(modelIDs) > a.cfg.BulkTagLimit {
		return domain.NewValidation(domain.FieldError{Field: "modelIds", Reason: "too many items"})
	}
	return nil
}

// requireVisibleModels 逐个确认模型存在且对主体可见；否则统一 domain.ErrNotFound。
func (a *App) requireVisibleModels(ctx context.Context, tx Tx, p domain.Principal, modelIDs []domain.ModelID) error {
	for _, id := range modelIDs {
		m, err := tx.Models().Get(ctx, id)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.ErrNotFound
			}
			return err
		}
		visible, err := a.authorizer.Visible(ctx, tx, p, m)
		if err != nil {
			return err
		}
		if !visible {
			return domain.ErrNotFound
		}
	}
	return nil
}

// rejectDuplicateVersionLabels 在写入前拦下"并入后同组版本号重复"。
//
// 现在是**一条**出口：与任何组员（含看不见的）重复都回 domain.ErrDuplicateVersion。
//
// 为什么曾经分成两条、又为什么改回来：旧实现把"只与不可见成员重复"单独回成
// domain.ErrConflict，注释称"不透露隐藏成员存在"——但它自己就是那个泄漏：
//   - 409 DUPLICATE_VERSION ⇒ 与可见成员重复；
//   - 409 CONFLICT          ⇒ 只与**不可见**成员重复。
//
// 两码一比，编辑者对任意标签都能确认"组里有一个我看不见的成员正好用它"，这是一个
// 精确的 1 bit 预言机（且不需要任何猜测）。改成同一个码后，响应只说"这个版本号已被
// 组内成员占用"，不再区分可见性。
//
// 残留推断（有意接受，写清楚免得下次又"发现"一遍）：把唯一性校验建在**全量**组员上，
// 就必然有"我一试就知道该标签被某个成员占着"这一位信息——它同样是并入被拒的原因。
// 要彻底消掉它，只能放弃跨可见性的唯一性（不同主体看到同组两个同号版本），那是
// ADR 0003 的语义改动，不在这次修复的范围里。相比原来：少了一整个 1 bit 的可见性区分，
// 也少了一次"逐个成员取 Versions"的调用。
//
// 只比较**非空** version_label：空串表示"未标版本"，同一组出现多个未标版本是正常形态
// （ADR 0003 §2.2：纯编号/无版本词元的素材不退化成版本号）。
// 已在组内的被并入成员先排除，再按新标签重新计入，避免自己和自己冲突。
func (a *App) rejectDuplicateVersionLabels(ctx context.Context, tx Tx, vis domain.VisibilityFilter, members []domain.ModelSummary, incoming []domain.ModelID) error {
	incomingSet := make(map[domain.ModelID]bool, len(incoming))
	for _, id := range incoming {
		incomingSet[id] = true
	}

	// full 是**全量**组员的版本号（GroupRepo.Members 是管理端视图，不做可见性收敛）。
	// 用全量做唯一性：跨可见性的重复必须拒绝，否则另一个能看见两人的主体会看到同号版本。
	full := make(map[string]bool, len(members))
	for _, m := range members {
		if incomingSet[m.ID] || m.VersionLabel == "" {
			continue
		}
		full[m.VersionLabel] = true
	}

	seenIncoming := make(map[string]domain.ModelID, len(incoming))
	for _, id := range incoming {
		label, err := versionLabelOf(ctx, tx, vis, id)
		if err != nil {
			return err
		}
		if label == "" {
			continue
		}
		// 三条都回同一个码：与组员重复 / 与本次一并并入的成员重复。
		// 不给"是否属于不可见成员"留任何可区分的出口（见函数注释）。
		if full[label] {
			return domain.ErrDuplicateVersion
		}
		if _, ok := seenIncoming[label]; ok {
			return domain.ErrDuplicateVersion
		}
		seenIncoming[label] = id
	}
	return nil
}

// versionLabelOf 取单个模型自己的版本号。
//
// 为什么绕 ModelRepo.Versions：端口上只有它能读到 version_label（ModelSummary 只在
// 管理端 Members 里出现，而 Members 是按组取的）。Versions 返回的是同组可见版本，
// 目标版本自己必在其中，取 ModelID 匹配的那一行即可；不为此扩持久层端口
// （T3/T4 已冻结，扩口要同时改两个适配器与 parity 用例）。
func versionLabelOf(ctx context.Context, tx Tx, vis domain.VisibilityFilter, modelID domain.ModelID) (string, error) {
	versions, err := tx.Models().Versions(ctx, vis, modelID)
	if err != nil {
		return "", err
	}
	for _, v := range versions {
		if v.ModelID == modelID {
			return v.VersionLabel, nil
		}
	}
	return "", nil
}

// splitGroupTitle 生成拆出新组的标题，确保附加后缀后仍满足 maxGroupTitleRunes（且不超 VARCHAR(255)）。
func splitGroupTitle(base string) string {
	maxBase := maxGroupTitleRunes - utf8.RuneCountInString(splitTitleSuffix)
	if maxBase < 0 {
		maxBase = 0
	}
	if utf8.RuneCountInString(base) > maxBase {
		base = string([]rune(base)[:maxBase])
	}
	return base + splitTitleSuffix
}

// splitGroupKey 生成拆出新组的组键。
//
// 形状 "<原组键>（拆分）:<随机后缀>"：
//   - 必须与原组键不同——GroupRepo.Ensure 是"同键即同组"，沿用原键会让拆出变成空操作；
//   - 后缀只要求唯一，不追求可读：多次拆出各得新组，避免两条互不相干的拆分结果
//     被 Ensure 合回同一个"（拆分）"组（那会违背管理员"这些版本不属于同一模型"的意图）。
func (a *App) splitGroupKey(base string) string {
	if utf8.RuneCountInString(base) > maxSplitGroupKeyBase {
		base = string([]rune(base)[:maxSplitGroupKeyBase])
	}
	return base + splitTitleSuffix + ":" + a.ids.NewID("")
}

// groupAuditDetail 统一审计 detail 形状：`group=<id> models=<n>`（裁决 7）。
func groupAuditDetail(groupID domain.ModelGroupID, members int) string {
	return fmt.Sprintf("group=%s models=%d", groupID, members)
}
