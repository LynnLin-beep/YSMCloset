package app

import (
	"context"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Reviews 返回一页待审队列，并给出**续页游标**（没有更多时为空串）。
//
// 脱敏口径（设计稿 §4.2）：管理员不具备某模型受限标签的组时不显示元数据，
// 只保留不透明 revision ID 与状态；redacted=true。
//
// 为什么要回传游标：这个接口一直接受 cursor，却从不回传它——于是任何客户端都只能拿到
// 第一页。队列按 `updated_at DESC` 排序（最新优先），积压超过一页时**最早的待审条目
// 永远不出现**，看起来像"没人提交过"。
//
// 游标就是本页最后一行的排序键 (updated_at, id)，用与检索同一套不透明编码（planner）：
// 客户端不该解释它，换页时原样回传即可。
func (a *App) Reviews(ctx context.Context, p domain.Principal, after string, limit int) ([]domain.ReviewItem, string, error) {
	if !p.IsAdmin() {
		return nil, "", domain.ErrForbidden
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var out []domain.ReviewItem
	var next string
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
			if err := a.planner.Validate(decoded, reviewFilterHash, p, vis.PolicyEpoch, vis.CatalogEpoch); err != nil {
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
			m, err := tx.Models().Get(ctx, item.ModelID)
			if err != nil {
				// 模型已消失：仍暴露不透明 ID，便于运维对账。
				item.Redacted = true
				item.DisplayName = ""
				item.Diagnostics = nil
				out = append(out, item)
				continue
			}
			// Version 绑定模型的 row_version（而不是 revision.Generation）：
			// 审核结论会改模型状态并递增 row_version，只有聚合版本能真正让
			// 重复/过期的审核请求被 412 拒绝；revision.Generation 创建后不再变化，
			// 用它做前置条件会永远成立（等于没有并发控制）。
			item.Version = m.RowVersion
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
		// 只有"满页"才可能还有下一页：少于一页说明已经到底，不回传游标（客户端据此停止）。
		if len(items) == limit && len(items) > 0 {
			last := items[len(items)-1]
			next = a.planner.Encode(domain.CursorPosition{
				UpdatedAtMicro: last.UpdatedAt.UnixMicro(),
				ModelID:        last.ModelID,
				// 队列没有筛选条件，但仍要一个非空 hash：Codec.Decode 把空 hash 当
				// "不是本服务签发的游标"（防伪造）。
				FilterHash:   reviewFilterHash,
				UserID:       string(vis.UserID),
				PolicyEpoch:  vis.PolicyEpoch,
				CatalogEpoch: vis.CatalogEpoch,
			})
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// reviewFilterHash 是审核队列游标的固定筛选标签（该队列没有筛选条件）。
const reviewFilterHash = "reviews:pending"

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
		m, err := tx.Models().Get(ctx, r.ModelID)
		if err != nil {
			return domain.ErrNotFound
		}
		// 前置条件绑定模型 row_version（与 GET 返回的 version 同源）。
		if expectedVersion != m.RowVersion {
			return domain.ErrPreconditionFailed
		}
		// 代次 CAS 仍用 revision.Generation 交给目录用例。
		if err := a.catalog.Review(ctx, tx, p, rev, r.Generation, decision); err != nil {
			return err
		}
		if decision.Approve && decision.RatingTagID != nil {
			// 审核用例已经改过模型状态（row_version 已递增），这里必须重新读取
			// 当前版本，否则自己的 PatchMetadata 会被自己的前置条件拒绝（412）。
			cur, err := tx.Models().Get(ctx, m.ID)
			if err != nil {
				return err
			}
			if _, err := tx.Models().PatchMetadata(ctx, cur.ID, cur.RowVersion, domain.MetadataPatch{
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
		item, err := a.reviewItemFor(ctx, tx, p, rev)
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

// reviewItemFor 组装单条待审信息（用于审核后的响应），并遵循与列表一致的脱敏口径。
func (a *App) reviewItemFor(ctx context.Context, tx Tx, p domain.Principal, rev domain.RevisionID) (*domain.ReviewItem, error) {
	r, err := tx.Revisions().Get(ctx, rev)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	m, err := tx.Models().Get(ctx, r.ModelID)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	ok, err := a.authorizer.VisibleForReview(ctx, tx, p, m)
	if err != nil {
		return nil, err
	}
	item := &domain.ReviewItem{
		RevisionID:   r.ID,
		ModelID:      r.ModelID,
		DisplayName:  m.DisplayName,
		State:        m.State,
		FormatFamily: r.FormatFamily,
		Capability:   r.Capability,
		Diagnostics:  r.Diagnostics,
		SubmittedAt:  r.CreatedAt,
		Version:      m.RowVersion,
	}
	if !ok {
		item.Redacted = true
		item.DisplayName = ""
		item.FormatFamily = ""
		item.Diagnostics = nil
		item.Capability = domain.CapabilitySet{}
	}
	return item, nil
}
