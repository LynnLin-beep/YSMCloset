package app

import (
	"context"
	"strconv"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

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
		spec, err := a.planner.Parse(req.Query, req.Filters, req.Limit)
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
		out = d
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PatchModel 编辑普通字段。校验顺序：404 → 403 → 412 → 422（由 catalog 实现）。
func (a *App) PatchModel(ctx context.Context, p domain.Principal, id domain.ModelID, expectedRowVersion int64, patch PatchRequest) (*domain.ModelDetail, error) {
	var out *domain.ModelDetail
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		mp := domain.MetadataPatch{
			DisplayName: patch.DisplayName,
			AddTags:     patch.AddTags,
			RemoveTags:  patch.RemoveTags,
		}
		updated, err := a.catalog.Patch(ctx, tx, p, id, expectedRowVersion, mp)
		if err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "model.patch", "model", string(id), ""); err != nil {
			return err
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
