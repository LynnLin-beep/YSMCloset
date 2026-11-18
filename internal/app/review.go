package app

import (
	"context"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// Reviews 返回待审队列。
//
// 脱敏口径（设计稿 §4.2）：管理员不具备某模型受限标签的组时不显示元数据，
// 只保留不透明 revision ID 与状态；redacted=true。
func (a *App) Reviews(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.ReviewItem, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var out []domain.ReviewItem
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		var pos *domain.CursorPosition
		if after != "" {
			decoded, err := a.planner.Decode(after)
			if err != nil {
				return err
			}
			pos = &decoded
		}
		items, err := tx.Models().ListPending(ctx, vis, pos, limit)
		if err != nil {
			return err
		}
		out = make([]domain.ReviewItem, 0, len(items))
		for i := range items {
			item := items[i]
			if r, err := tx.Revisions().Get(ctx, item.RevisionID); err == nil {
				item.Version = r.Generation
			}
			m, err := tx.Models().Get(ctx, item.ModelID)
			if err != nil {
				// 模型已消失：仍暴露不透明 ID，便于运维对账。
				item.Redacted = true
				item.DisplayName = ""
				item.Diagnostics = nil
				out = append(out, item)
				continue
			}
			ok, err := a.authorizer.VisibleForReview(ctx, tx, p, m)
			if err != nil {
				return err
			}
			if !ok {
				item.Redacted = true
				item.DisplayName = ""
				item.FormatFamily = ""
				item.Diagnostics = nil
				item.Capability = domain.CapabilitySet{}
			}
			out = append(out, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DecideReview 处理审核结论：批准则发布候选版本并按结论绑定年龄分级。
//
// 年龄分级属受控标签，只能经此路径写入（设计稿 §4.1、§4.2）。
func (a *App) DecideReview(ctx context.Context, p domain.Principal, rev domain.RevisionID, expectedVersion int64, decision ReviewDecision) (*domain.ReviewItem, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out *domain.ReviewItem
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		r, err := tx.Revisions().Get(ctx, rev)
		if err != nil {
			return domain.ErrNotFound
		}
		if err := a.catalog.Review(ctx, tx, p, rev, expectedVersion, decision); err != nil {
			return err
		}
		if decision.Approve && decision.RatingTagID != nil {
			m, err := tx.Models().Get(ctx, r.ModelID)
			if err != nil {
				return err
			}
			if _, err := tx.Models().PatchMetadata(ctx, m.ID, m.RowVersion, domain.MetadataPatch{
				AddTags: []domain.TagID{*decision.RatingTagID},
			}, domain.Time(a.clock.Now())); err != nil {
				return err
			}
			// 审核通过同时验收来源：新来源登记为 pending，只有验收后才允许进入可见集
			// （可见性谓词要求 source.status='active'，设计稿 §4.2）。
			if err := tx.Sources().SetStatus(ctx, m.SourceID, domain.SourceActive, domain.Time(a.clock.Now())); err != nil {
				return err
			}
		}
		action := "review.reject"
		if decision.Approve {
			action = "review.approve"
		}
		if err := a.audit(ctx, tx, p, action, "revision", string(rev), decision.Reason); err != nil {
			return err
		}
		item, err := a.reviewItemFor(ctx, tx, rev)
		if err != nil {
			return err
		}
		out = item
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// reviewItemFor 组装单条待审信息（用于审核后的响应）。
func (a *App) reviewItemFor(ctx context.Context, tx Tx, rev domain.RevisionID) (*domain.ReviewItem, error) {
	r, err := tx.Revisions().Get(ctx, rev)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	m, err := tx.Models().Get(ctx, r.ModelID)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	return &domain.ReviewItem{
		RevisionID:   r.ID,
		ModelID:      r.ModelID,
		DisplayName:  m.DisplayName,
		State:        m.State,
		FormatFamily: r.FormatFamily,
		Capability:   r.Capability,
		Diagnostics:  r.Diagnostics,
		SubmittedAt:  r.CreatedAt,
		Version:      r.Generation,
	}, nil
}
