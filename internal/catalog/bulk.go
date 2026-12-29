package catalog

import (
	"context"
	"errors"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// BulkTag 对一批模型原子地增删标签。
//
// 原子性：先把整批对象与标签全部校验完，再逐条写入。任一对象不可编辑或
// 版本不符，则整批不生效（调用方事务回滚；本实现也不会写出半批）。
//
// 错误判定顺序固定为 404（不存在或不可见）→ 403（角色不足或受控标签）
// → 412（row_version 不符），与 httpapi 的映射顺序一致。
func (s *Service) BulkTag(ctx context.Context, tx app.Tx, p domain.Principal, req app.BulkTagRequest) (*app.BulkTagResult, error) {
	addTags := dedupeTagIDs(req.AddTags)
	removeTags := dedupeTagIDs(req.RemoveTags)

	if err := validateBulkRequest(req, addTags, removeTags); err != nil {
		return nil, err
	}

	// 第一遍：404。不存在与不可见对外不可区分。
	models := make([]*domain.Model, len(req.Items))
	for i, item := range req.Items {
		m, err := tx.Models().Get(ctx, item.ModelID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, domain.ErrNotFound
			}
			return nil, err
		}
		if m == nil {
			return nil, domain.ErrNotFound
		}
		if err := s.visible(ctx, tx, p, m); err != nil {
			return nil, err
		}
		models[i] = m
	}

	// 第二遍：403。角色不足，或请求涉及受控标签（年龄分级/受限标签）。
	if !p.IsEditor() {
		return nil, domain.ErrForbidden
	}
	for _, id := range addTags {
		if err := s.checkEditableTag(ctx, tx, id, "addTags"); err != nil {
			return nil, err
		}
	}
	for _, id := range removeTags {
		if err := s.checkEditableTag(ctx, tx, id, "removeTags"); err != nil {
			return nil, err
		}
	}

	// 第三遍：412。逐项 If-Match 语义：任一项过期即整批失败。
	for i, item := range req.Items {
		if item.ExpectedRowVersion != models[i].RowVersion {
			return nil, domain.ErrPreconditionFailed
		}
	}

	// 全部校验通过后才写入；整批只递增一次目录代次。
	now := s.now()
	updated := make([]app.BulkTagOutcome, 0, len(req.Items))
	for _, item := range req.Items {
		newVersion, err := tx.Models().PatchMetadata(ctx, item.ModelID, item.ExpectedRowVersion, domain.MetadataPatch{
			AddTags:    addTags,
			RemoveTags: removeTags,
		}, now)
		if err != nil {
			return nil, err
		}
		updated = append(updated, app.BulkTagOutcome{ModelID: item.ModelID, RowVersion: newVersion})
	}
	if err := bumpCatalog(ctx, tx, now); err != nil {
		return nil, err
	}
	return &app.BulkTagResult{Updated: updated}, nil
}

// validateBulkRequest 只做请求级校验（422），不访问仓储。
func validateBulkRequest(req app.BulkTagRequest, addTags, removeTags []domain.TagID) error {
	if len(req.Items) == 0 {
		return domain.NewValidation(domain.FieldError{Field: "items", Reason: "must not be empty"})
	}
	if len(req.Items) > MaxBulkItems {
		return domain.NewValidation(domain.FieldError{Field: "items", Reason: "too many items"})
	}
	if len(addTags) == 0 && len(removeTags) == 0 {
		return domain.NewValidation(domain.FieldError{Field: "addTags", Reason: "no tag change requested"})
	}
	for _, id := range addTags {
		if containsTag(removeTags, id) {
			return domain.NewValidation(domain.FieldError{
				Field:  "removeTags",
				Reason: "tag also listed in addTags",
			})
		}
	}
	// 同一模型重复出现会让逐项 CAS 语义含糊，直接拒绝。
	seen := make(map[domain.ModelID]struct{}, len(req.Items))
	for _, item := range req.Items {
		if item.ModelID == "" {
			return domain.NewValidation(domain.FieldError{Field: "items", Reason: "missing modelId"})
		}
		if _, dup := seen[item.ModelID]; dup {
			return domain.NewValidation(domain.FieldError{Field: "items", Reason: "duplicate modelId"})
		}
		seen[item.ModelID] = struct{}{}
	}
	return nil
}
