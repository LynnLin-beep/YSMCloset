package app

import (
	"context"
	"strconv"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Tags 列出标签定义（管理员）。
func (a *App) Tags(ctx context.Context, p domain.Principal, typ *domain.TagType, after string, limit int) ([]domain.Tag, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var out []domain.Tag
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Tags().List(ctx, typ, domain.TagID(after), limit)
		return err
	})
	return out, err
}

// CreateTag 创建标签（管理员）；同类型规范名唯一由仓储约束。
func (a *App) CreateTag(ctx context.Context, p domain.Principal, typ domain.TagType, name string) (*domain.Tag, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if !typ.Valid() {
		return nil, domain.NewValidation(domain.FieldError{Field: "type", Reason: "unknown tag type"})
	}
	if name == "" {
		return nil, domain.NewValidation(domain.FieldError{Field: "name", Reason: "required"})
	}
	canonical := normalizeForTag(name)
	tag := domain.Tag{ID: domain.TagID(a.ids.NewID(PrefixTag)), Type: typ, Name: name, Canonical: canonical}
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if err := tx.Tags().Create(ctx, tag); err != nil {
			return err
		}
		return a.audit(ctx, tx, p, "tag.create", "tag", string(tag.ID), string(typ))
	})
	if err != nil {
		return nil, err
	}
	return &tag, nil
}

// RenameTag 重命名标签（管理员）。
func (a *App) RenameTag(ctx context.Context, p domain.Principal, id domain.TagID, name string) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	if name == "" {
		return domain.NewValidation(domain.FieldError{Field: "name", Reason: "required"})
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Tags().Get(ctx, id); err != nil {
			return domain.ErrNotFound
		}
		if err := tx.Tags().Rename(ctx, id, name, normalizeForTag(name)); err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "tag.rename", "tag", string(id), name); err != nil {
			return err
		}
		return tx.Settings().BumpCatalog(ctx, domain.Time(a.clock.Now()))
	})
}

// MergeTags 合并标签：from 的引用迁移到 into（管理员）。
func (a *App) MergeTags(ctx context.Context, p domain.Principal, from, into domain.TagID) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	if from == into {
		return domain.NewValidation(domain.FieldError{Field: "into", Reason: "must differ from source"})
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Tags().Get(ctx, from); err != nil {
			return domain.ErrNotFound
		}
		if _, err := tx.Tags().Get(ctx, into); err != nil {
			return domain.ErrNotFound
		}
		if err := tx.Tags().Merge(ctx, from, into); err != nil {
			return err
		}
		if err := a.audit(ctx, tx, p, "tag.merge", "tag", string(from), string(into)); err != nil {
			return err
		}
		return tx.Settings().BumpCatalog(ctx, domain.Time(a.clock.Now()))
	})
}

// Policies 列出受限标签策略（管理员）。
func (a *App) Policies(ctx context.Context, p domain.Principal) ([]domain.TagPolicy, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out []domain.TagPolicy
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Policies().All(ctx)
		return err
	})
	return out, err
}

// PolicyImpact 展示策略变更影响面：只统计调用方自身可见的模型。
func (a *App) PolicyImpact(ctx context.Context, p domain.Principal, tagID domain.TagID) (*PolicyImpact, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	var out PolicyImpact
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Tags().Get(ctx, tagID); err != nil {
			return domain.ErrNotFound
		}
		total, err := tx.Tags().CountReferences(ctx, tagID)
		if err != nil {
			return err
		}
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		visible, err := tx.Models().CountVisibleWithTag(ctx, vis, tagID)
		if err != nil {
			return err
		}
		out = PolicyImpact{TagID: tagID, AffectedCount: total, VisibleToCaller: visible}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SetPolicy 用给定组集合整体替换受限标签策略（管理员）。
//
// 空集合表示任何人都不可读（设计稿 §4.1）。变更与代次递增同事务提交，
// 使旧游标与旧预览订阅立即失效。
func (a *App) SetPolicy(ctx context.Context, p domain.Principal, tagID domain.TagID, groupIDs []domain.GroupID, expectedVersion *int64) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	now := domain.Time(a.clock.Now())
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Tags().Get(ctx, tagID); err != nil {
			return domain.ErrNotFound
		}
		for _, gid := range groupIDs {
			if _, err := tx.Identities().GroupByID(ctx, gid); err != nil {
				return domain.NewValidation(domain.FieldError{Field: "groupIds", Reason: "unknown group"})
			}
		}
		applied, err := tx.Policies().SetIfMatch(ctx, tagID, groupIDs, expectedVersion, now)
		if err != nil {
			return err
		}
		if !applied {
			// 条件不成立：什么都不写（含审计与代次递增），交给调用方回 412。
			return domain.ErrPreconditionFailed
		}
		if err := a.audit(ctx, tx, p, "policy.set", "tag", string(tagID), "groups="+strconv.Itoa(len(groupIDs))); err != nil {
			return err
		}
		return tx.Settings().BumpPolicy(ctx, now)
	})
}

// Audit 查询审计（管理员）。
// Audit 查询审计（管理员），并给出**续页游标**（没有更多时为空串）。
//
// 为什么要回传游标：`GET /admin/audit` 一直接受 `cursor` 却不回传它，于是界面只能看
// 第一页。超过一页之后，更早的 `policy.set` / `source.rename` 再也翻不到——事后追责
// 断链，而这正是审计表存在的意义。游标就是本页最后一行的 ID（仓储按 at/id 倒序续页）。
func (a *App) Audit(ctx context.Context, p domain.Principal, f domain.AuditFilter) ([]domain.AuditEvent, string, error) {
	if !p.IsAdmin() {
		return nil, "", domain.ErrForbidden
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	var out []domain.AuditEvent
	var next string
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		var err error
		out, err = tx.Audit().List(ctx, f)
		if err != nil {
			return err
		}
		// 只有满页才可能还有更早的行。
		if len(out) == f.Limit {
			next = string(out[len(out)-1].ID)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}
