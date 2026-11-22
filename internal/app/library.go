package app

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// maxNotesRunes 是版本备注长度上限（设计稿 §7：≤1000，按字符计）。
//
// 与 models.notes 的 VARCHAR(1000) 对齐：适配器不做截断，超长在 MariaDB 严格模式下
// 会直接报错（500），因此必须在用例层先拒。
const maxNotesRunes = 1000

// 游标的收敛模式前缀（grouped / ungrouped）。
//
// 为什么需要它：游标的过滤哈希只绑定"筛选 + 关键词"，而收敛模式改变了**返回集合本身**——
// 收敛时一行代表整组、取的是代表版本的 updated_at，逐版本时每组有 N 行。
// 不绑定模式的话，`grouped=true` 拿到的 (updated_at, id) 游标切到 `grouped=false`
// 继续翻页会静默漏行/重复（两个集合的排序键没有可比性），且不报任何错。
//
// 形状选择在应用层加前缀而不是给 QueryPlanner.FilterHash 加参数：FilterHash 是 T2
// 的冻结契约，codec 对哈希只做不透明字符串比较，加前缀即可让 游标↔模式 一一对应。
// 代价：旧游标没有前缀 → 与当前哈希不等 → domain.ErrCursorStale（保守失效，
// 客户端重新拉第一页），这是期望行为，不是兼容性事故。
const (
	cursorModePrefixGrouped   = "g:"
	cursorModePrefixUngrouped = "u:"
)

// cursorModeHash 把过滤哈希与收敛模式绑成一个游标绑定值。
func cursorModeHash(filterHash string, ungrouped bool) string {
	if ungrouped {
		return cursorModePrefixUngrouped + filterHash
	}
	return cursorModePrefixGrouped + filterHash
}

// Search 在可见集合内检索：关键词 + 分面 + 稳定游标。
//
// 不变量（设计稿 §4.1、§4.2）：
//   - 一切计数与条目都来自 Resolve 产出的可见集，不接受调用方自造的可见集。
//   - 游标绑定筛选条件、收敛模式、用户与两份代次；不匹配即 domain.ErrCursorStale。
func (a *App) Search(ctx context.Context, p domain.Principal, req SearchRequest) (*SearchResult, error) {
	var out SearchResult
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		spec, err := a.planner.Parse(req.Query, req.Filters, req.Limit, domain.WithUngrouped(req.Ungrouped))
		if err != nil {
			return err
		}
		limit := spec.Limit
		// 哈希绑定收敛模式：同一逻辑查询在两种模式下签发的游标互不通用
		// （交叉使用 → ErrCursorStale，见 cursorModeHash 的说明）。
		hash := cursorModeHash(a.planner.FilterHash(req.Filters, req.Query), spec.Ungrouped)
		if req.Cursor != "" {
			pos, err := a.planner.Decode(req.Cursor)
			if err != nil {
				return err
			}
			if err := a.planner.Validate(pos, hash, p, vis.PolicyEpoch, vis.CatalogEpoch); err != nil {
				return err
			}
			spec.After = &pos
		}
		res, err := a.searchWithCache(ctx, tx, vis, spec)
		if err != nil {
			return err
		}
		out = SearchResult{AppliedLimit: limit}
		if res.res == nil {
			return nil
		}
		items := res.res.Items
		if len(items) > limit {
			items = items[:limit]
			last := items[len(items)-1]
			// offset 提示（设计稿 §11.3）：本页**末行**在代表 id 快照里的下标，续页从它
			// 后面一行开始。没有快照可用时（start<0）留零值——游标里就不带 offset，
			// 命中路径会退回有序定位（见 app/searchcache.go 的 idSnapshot.locate）。
			// 提示只是提示：命中路径会核对 (updatedAt,id) 是否真在该下标上。
			offset := 0
			if res.start != noSnapshotStart {
				offset = res.start + limit - 1
			}
			out.NextCursor = a.planner.Encode(domain.CursorPosition{
				UpdatedAtMicro: last.UpdatedAt.UTC().UnixMicro(),
				ModelID:        last.ID,
				FilterHash:     hash,
				UserID:         string(p.UserID),
				PolicyEpoch:    vis.PolicyEpoch,
				CatalogEpoch:   vis.CatalogEpoch,
				Offset:         offset,
			})
		}
		out.Items = items
		out.Facets = res.res.Facets
		out.TotalEstimate = res.res.TotalEstimate
		out.PolicyEpoch = vis.PolicyEpoch
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Suggest 返回可见集合内的标签联想。
func (a *App) Suggest(ctx context.Context, p domain.Principal, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	var out []domain.TagSuggestion
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		out, err = tx.Models().SuggestVisible(ctx, vis, prefix, types, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ModelDetail 返回详情；不可见时按 domain.ErrNotFound 处理（对外统一 404）。
//
// 详情同时填充同组可见版本（设计稿 §5.2）：版本下拉要能直接渲染，不能要求
// 客户端再发一次 GET /models/{id}/versions；两边都用适配器的同一个 Versions
// （同一次"可见性先于收敛"），因此 versions[] 与 /versions 端点必然同构。
// 这里用 fillDetailVersions 填充（PATCH 的响应复用同一段，保证两边同构），
// 避免为了复用再查一次 Detail。
func (a *App) ModelDetail(ctx context.Context, p domain.Principal, id domain.ModelID) (*domain.ModelDetail, error) {
	var out *domain.ModelDetail
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		d, err := tx.Models().Detail(ctx, vis, id)
		if err != nil {
			return err
		}
		if err := a.fillDetailVersions(ctx, tx, vis, d); err != nil {
			return err
		}
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// fillDetailVersions 用**同一段逻辑**填充详情的同组可见版本，并把组计数收敛到可见口径。
//
// 为什么必须抽成一段而不是 GET/PATCH 各写一遍：
//   - 两个端点返回的是同一个 domain.ModelDetail，前端保存备注成功后直接
//     setDetail(next)。适配器的 Detail **不填** Versions（字段 omitempty），
//     只要有一条路径漏填，版本下拉就会在"保存成功"的那一刻消失；
//   - 两处复用同一函数，才能保证响应逐字段同构（而不是"数量碰巧一样"）。
//
// 为什么组计数要用 VersionCount 覆盖：detail.Group 来自 GroupRepo.Get，它的
// MemberCount 是组内**全量**成员数（管理视图口径）。详情是给普通读者看的：
// 组里实际有 3 个版本、其中 1 个被 ACL 挡掉时，若 memberCount 仍是 3，读者就能
// 据此确认"还有一个我看不见的版本"——这是一条 ACL 侧信道。这里直接复用适配器
// 已算好的 VersionCount（与版本列表同一次可见性判定），不再单独计数，避免两个
// 数字互相矛盾。
func (a *App) fillDetailVersions(ctx context.Context, tx Tx, vis domain.VisibilityFilter, d *domain.ModelDetail) error {
	versions, err := tx.Models().Versions(ctx, vis, d.ID)
	if err != nil {
		return err
	}
	d.Versions = versions
	if d.Group != nil {
		d.Group.MemberCount = d.VersionCount
	}
	return nil
}

// PatchModel 编辑普通字段。校验顺序：404 → 403 → 412 → 422。
//
// notes 的长度校验在**事务内**、且排在 404/403/412 之后（ensurePatchable）：
// 它是纯请求体约束，但若在权限/存在性/版本冲突判定之前报 422，越权或拿着旧版本号的
// 调用方会先被引到"字段格式"上——同一个 PATCH 端点在两种失败原因下给出不同的首选
// 提示，与仓库统一的错误优先级（404 → 403 → 412 → 422）不一致。
// 代价是 app 侧先做一遍与 catalog 同源的判定；权威仍在 catalog.Patch（它会在同一事务
// 里再判一次），这里只决定"该以哪个错误先返回"，不做任何写入。
func (a *App) PatchModel(ctx context.Context, p domain.Principal, id domain.ModelID, expectedRowVersion int64, patch PatchRequest) (*domain.ModelDetail, error) {
	var out *domain.ModelDetail
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		// 顺序门：让 404/403/412 先于 422（规则与 catalog.Patch 同源，见函数注释）。
		if err := a.ensurePatchable(ctx, tx, p, id, expectedRowVersion); err != nil {
			return err
		}
		if patch.Notes != nil {
			// 按 rune 计：1000 个汉字是 3000 字节，按字节算会把合法的中文备注判成超长。
			if utf8.RuneCountInString(*patch.Notes) > maxNotesRunes {
				return domain.NewValidation(domain.FieldError{Field: "notes", Reason: "too long"})
			}
		}
		mp := domain.MetadataPatch{
			DisplayName: patch.DisplayName,
			AddTags:     patch.AddTags,
			RemoveTags:  patch.RemoveTags,
			Notes:       patch.Notes,
		}
		updated, err := a.catalog.Patch(ctx, tx, p, id, expectedRowVersion, mp)
		if err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "model.patch", "model", string(id), ""); err != nil {
			return err
		}
		// 备注单独记一条审计：它是"这个版本要什么 YSM mod 版本"的依据，
		// 混在 model.patch 里无法回答"谁什么时候改了备注"（设计稿 §10）。
		if patch.Notes != nil {
			if err := a.audit(ctx, tx, p, "model.notes_update", "model", string(id), notesAuditDetail(*patch.Notes)); err != nil {
				return err
			}
		}
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		d, err := tx.Models().Detail(ctx, vis, updated.ID)
		if err != nil {
			return err
		}
		// 与 GET 详情走同一段填充：否则 PATCH 的响应缺 versions（omitempty），
		// 前端保存成功后 setDetail(next) 会把版本面板清空。
		if err := a.fillDetailVersions(ctx, tx, vis, d); err != nil {
			return err
		}
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 标签变了：若该根开启了文件名同步，按标签重命名源文件（失败不影响已提交的标签）。
	if len(patch.AddTags) > 0 || len(patch.RemoveTags) > 0 {
		a.syncModelFilename(ctx, id)
	}
	return out, nil
}

// ensurePatchable 按仓库统一顺序做 PATCH 的前置判定：404 → 403 → 412。
//
// 三条规则与 catalog.Patch 完全同源，不引入第二套口径：
//   - 不存在与不可见同形 → domain.ErrNotFound（走 Authorizer.Visible，与可见集同一判定）；
//   - 不能编辑该模型 → domain.ErrForbidden（用 p.IsEditor()，与 catalog.Patch 逐字同谓词）；
//   - row_version 不符 → domain.ErrPreconditionFailed（catalog 仍是 CAS 的权威）。
//
// 为什么可见性走 Authorizer.Visible、而角色判定不调 Authorizer.Editable：
// Editable 在生产实现里就是 `p.IsEditor() && Visible(...)`（见 wire.authorizer），
// 再调一次等于把可见性判两遍；而且一旦 Editable 的实现漂移（例如未来允许"组所有者"
// 编辑），这里的 403 就会与 catalog.Patch 的 p.IsEditor() 分叉——app 放行、catalog 拒绝，
// 对外表现是 500 而不是 403。谓词只留一处，顺序仍由本函数决定。
//
// 存在的意义只是**顺序**：没有它，notes 的 422 会抢在 404/403/412 前面。
func (a *App) ensurePatchable(ctx context.Context, tx Tx, p domain.Principal, id domain.ModelID, expectedRowVersion int64) error {
	m, err := tx.Models().Get(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrNotFound
		}
		return err
	}
	// 防御端口违约（Get 返回 (nil, nil)）：解引用会变成 500，而对外的正确形状是 404。
	if m == nil {
		return domain.ErrNotFound
	}
	visible, err := a.authorizer.Visible(ctx, tx, p, m)
	if err != nil {
		return err
	}
	if !visible {
		return domain.ErrNotFound
	}
	if !p.IsEditor() {
		return domain.ErrForbidden
	}
	if expectedRowVersion != m.RowVersion {
		return domain.ErrPreconditionFailed
	}
	return nil
}

// notesAuditDetail 只记长度与"是否清空"，不复制备注全文。
//
// 备注可能很长（≤1000 字符）且属于用户内容；审计要能回答"改过没有、改多长"，
// 不需要把全文再存一份（审计表按 append-only 长期保留）。
func notesAuditDetail(notes string) string {
	if notes == "" {
		return "cleared"
	}
	return "chars=" + strconv.Itoa(utf8.RuneCountInString(notes))
}

// BulkTag 批量打标：整批原子。
func (a *App) BulkTag(ctx context.Context, p domain.Principal, req BulkTagRequest) (*BulkTagResult, error) {
	if len(req.Items) > a.cfg.BulkTagLimit {
		return nil, domain.NewValidation(domain.FieldError{Field: "items", Reason: "too many items"})
	}
	var out *BulkTagResult
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		res, err := a.catalog.BulkTag(ctx, tx, p, req)
		if err != nil {
			return err
		}
		out = res
		return a.audit(ctx, tx, p, "model.bulk_tag", "model", "", "items="+strconv.Itoa(len(req.Items)))
	})
	if err != nil {
		return nil, err
	}
	// 批量打了标签：逐个尝试文件名同步（同一根是否开启由同步层判断）。
	if len(req.AddTags) > 0 || len(req.RemoveTags) > 0 {
		for _, item := range req.Items {
			a.syncModelFilename(ctx, item.ModelID)
		}
	}
	return out, nil
}
