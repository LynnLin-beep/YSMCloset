package app

import (
	"context"
	"strconv"
	"unicode/utf8"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// maxNotesRunes 是版本备注长度上限（设计稿 §7：≤1000，按字符计）。
//
// 与 models.notes 的 VARCHAR(1000) 对齐：适配器不做截断，超长在 MariaDB 严格模式下
// 会直接报错（500），因此必须在用例层先拒。
const maxNotesRunes = 1000

// Search 在可见集合内检索：关键词 + 分面 + 稳定游标。
//
// 不变量（设计稿 §4.1、§4.2）：
//   - 一切计数与条目都来自 Resolve 产出的可见集，不接受调用方自造的可见集。
//   - 游标绑定筛选条件、用户与两份代次；不匹配即 domain.ErrCursorStale。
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
		hash := a.planner.FilterHash(req.Filters, req.Query)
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
		res, err := tx.Models().SearchVisible(ctx, vis, spec)
		if err != nil {
			return err
		}
		out = SearchResult{AppliedLimit: limit}
		if res == nil {
			return nil
		}
		items := res.Items
		if len(items) > limit {
			items = items[:limit]
			last := items[len(items)-1]
			out.NextCursor = a.planner.Encode(domain.CursorPosition{
				UpdatedAtMicro: last.UpdatedAt.UTC().UnixMicro(),
				ModelID:        last.ID,
				FilterHash:     hash,
				UserID:         string(p.UserID),
				PolicyEpoch:    vis.PolicyEpoch,
				CatalogEpoch:   vis.CatalogEpoch,
			})
		}
		out.Items = items
		out.Facets = res.Facets
		out.TotalEstimate = res.TotalEstimate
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
// 这里在 Detail 之后直接取版本，避免为了复用再查一次 Detail。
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
		// Detail 已确认目标对主体可见，这里直接取同组版本（不可见版本不会出现）。
		versions, err := tx.Models().Versions(ctx, vis, id)
		if err != nil {
			return err
		}
		d.Versions = versions
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PatchModel 编辑普通字段。校验顺序：404 → 403 → 412 → 422（由 catalog 实现）。
//
// notes 例外地在进入事务前做长度校验：它是纯请求体约束（不依赖被改对象的任何状态），
// 先拒掉超长请求体可以少开一次事务；代价是"越权 + 超长"会先看到 422——
// 422 只反映请求体本身，不泄露资源是否存在，因此不影响 404/403 的防泄漏口径。
func (a *App) PatchModel(ctx context.Context, p domain.Principal, id domain.ModelID, expectedRowVersion int64, patch PatchRequest) (*domain.ModelDetail, error) {
	if patch.Notes != nil {
		// 按 rune 计：1000 个汉字是 3000 字节，按字节算会把合法的中文备注判成超长。
		if utf8.RuneCountInString(*patch.Notes) > maxNotesRunes {
			return nil, domain.NewValidation(domain.FieldError{Field: "notes", Reason: "too long"})
		}
	}
	var out *domain.ModelDetail
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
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
		out, err = tx.Models().Detail(ctx, vis, updated.ID)
		return err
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
