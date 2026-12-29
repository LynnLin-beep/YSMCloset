package catalog

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

// Patch 修改普通字段（显示名与非受控标签）。
//
// 授权与并发判定顺序固定为：404（不存在或不可见）→ 403（角色/受控标签）
// → 412（row_version 不符）→ 422（请求内容非法）。
//
// 成功后在同一事务内：写补丁 → 按新显示名重算 search_key → 递增 catalog_epoch
// （仓储提供 SettingsRepo 时），使既有游标失效。
func (s *Service) Patch(ctx context.Context, tx app.Tx, p domain.Principal, id domain.ModelID, expected int64, patch domain.MetadataPatch) (*domain.Model, error) {
	m, err := tx.Models().Get(ctx, id)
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
	if !p.IsEditor() {
		return nil, domain.ErrForbidden
	}
	if expected != m.RowVersion {
		return nil, domain.ErrPreconditionFailed
	}

	clean, err := s.validatePatch(ctx, tx, patch)
	if err != nil {
		return nil, err
	}

	now := s.now()
	newVersion, err := tx.Models().PatchMetadata(ctx, m.ID, expected, clean, now)
	if err != nil {
		// 判定与写入之间的竞态由仓储以 row_version 兜底。
		return nil, err
	}

	displayName := m.DisplayName
	if clean.DisplayName != nil {
		displayName = *clean.DisplayName
	}
	searchKey := search.SearchKey(displayName)
	if err := tx.Models().UpdateSearchKey(ctx, m.ID, searchKey); err != nil {
		return nil, err
	}
	if err := bumpCatalog(ctx, tx, now); err != nil {
		return nil, err
	}

	out := *m
	out.DisplayName = displayName
	out.SearchKey = searchKey
	out.RowVersion = newVersion
	out.UpdatedAt = now
	return &out, nil
}

// validatePatch 规整并校验补丁内容，返回可下发给仓储的净化副本。
func (s *Service) validatePatch(ctx context.Context, tx app.Tx, patch domain.MetadataPatch) (domain.MetadataPatch, error) {
	clean := domain.MetadataPatch{
		AddTags:    dedupeTagIDs(patch.AddTags),
		RemoveTags: dedupeTagIDs(patch.RemoveTags),
		// Notes 原样透传：长度上限（≤1000 字符）由 app.PatchModel 校验，
		// 这里不复制那条规则（同一约束只留一个判定点）。但**必须显式赋值**：
		// clean 是新构造的结构体，漏了这一行会把备注静默丢掉——
		// 表现是 PATCH 返回 200、详情里备注却没变，且没有任何报错。
		Notes: patch.Notes,
	}

	if patch.DisplayName != nil {
		// 名称保留原文，只裁掉首尾空白：空白名称无意义。
		name := strings.TrimSpace(*patch.DisplayName)
		if name == "" {
			return domain.MetadataPatch{}, domain.NewValidation(domain.FieldError{
				Field:  "displayName",
				Reason: "must not be blank",
			})
		}
		if utf8.RuneCountInString(name) > MaxDisplayNameRunes {
			return domain.MetadataPatch{}, domain.NewValidation(domain.FieldError{
				Field:  "displayName",
				Reason: "too long",
			})
		}
		clean.DisplayName = &name
	}

	for _, tagID := range clean.AddTags {
		if containsTag(clean.RemoveTags, tagID) {
			return domain.MetadataPatch{}, domain.NewValidation(domain.FieldError{
				Field:  "removeTags",
				Reason: "tag also listed in addTags",
			})
		}
	}

	for _, tagID := range clean.AddTags {
		if err := s.checkEditableTag(ctx, tx, tagID, "addTags"); err != nil {
			return domain.MetadataPatch{}, err
		}
	}
	for _, tagID := range clean.RemoveTags {
		if err := s.checkEditableTag(ctx, tx, tagID, "removeTags"); err != nil {
			return domain.MetadataPatch{}, err
		}
	}

	return clean, nil
}
