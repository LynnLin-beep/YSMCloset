package catalog

import (
	"context"
	"errors"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// checkEditableTag 校验标签可经普通编辑接口修改。
//
// 受控标签（年龄分级与受限标签）只能经审核用例修改（设计稿 §4.2），
// 普通编辑命中即 domain.ErrForbidden；未知标签是请求错误，返回 422。
func (s *Service) checkEditableTag(ctx context.Context, tx app.Tx, id domain.TagID, field string) error {
	tag, err := tx.Tags().Get(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.NewValidation(domain.FieldError{Field: field, Reason: "unknown tag"})
		}
		return err
	}
	if tag == nil {
		return domain.NewValidation(domain.FieldError{Field: field, Reason: "unknown tag"})
	}
	// 年龄分级：受控字段，只能经 Review 写入。
	if tag.Type == domain.TagRating {
		return domain.ErrForbidden
	}
	policy, err := tx.Policies().ForTag(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		return err
	}
	// 有 tag_policy 即为受限标签：普通编辑接口不得改动。
	if policy != nil {
		return domain.ErrForbidden
	}
	return nil
}

// dedupeTagIDs 保序去重；空输入返回 nil。
func dedupeTagIDs(ids []domain.TagID) []domain.TagID {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[domain.TagID]struct{}, len(ids))
	out := make([]domain.TagID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// containsTag 报告集合中是否含某个标签 ID。
func containsTag(ids []domain.TagID, want domain.TagID) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}
