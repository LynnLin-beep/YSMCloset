package app

import (
	"context"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 注意：绑定仓储（BindingRepo）不挂在 Store 的事务上。
//
// 原因是 SQLite 连接池被限制为 1（单写者）：在 store.WithTx 内部再调用使用独立连接的
// 仓储会**自锁**（外层事务占着唯一连接，内层永远等不到）。因此绑定类用例采用
// 「读事务 → 独立写 → 审计事务」的分段写法，并在下方注明补偿逻辑。

// CreateBinding 把不可解码的原包来源绑定到明文预览来源（管理员）。
//
// 设计稿 §5.2：绑定锁到原包**确切摘要与版本**；原包内容变化即失效。
// 这里只做登记与校验，不提升原包能力（原包仍按 index-only 展示）。
func (a *App) CreateBinding(ctx context.Context, p domain.Principal, packageSourceID, plainSourceID domain.SourceID, packageVersion string) (*domain.PreviewBinding, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if a.bindings == nil {
		return nil, domain.ErrUnsupported
	}
	if packageSourceID == "" || plainSourceID == "" {
		return nil, domain.NewValidation(domain.FieldError{Field: "packageSourceId", Reason: "required"})
	}
	if packageSourceID == plainSourceID {
		return nil, domain.NewValidation(domain.FieldError{Field: "plainSourceId", Reason: "must differ from package"})
	}

	var digest string
	if err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		pkg, err := tx.Sources().Get(ctx, packageSourceID)
		if err != nil {
			return domain.ErrNotFound
		}
		if _, err := tx.Sources().Get(ctx, plainSourceID); err != nil {
			return domain.ErrNotFound
		}
		if pkg.ContentDigest == "" {
			// 没有摘要就无法锁定内容，绑定会在下次对账时变成不可验证的承诺。
			return domain.NewValidation(domain.FieldError{Field: "packageSourceId", Reason: "source has no content digest"})
		}
		digest = pkg.ContentDigest
		return nil
	}); err != nil {
		return nil, err
	}

	binding := domain.PreviewBinding{
		ID:              a.ids.NewID("bind"),
		PackageSourceID: packageSourceID,
		PlainSourceID:   plainSourceID,
		PackageDigest:   digest,
		PackageVersion:  packageVersion,
		CreatedBy:       p.UserID,
		CreatedAt:       domain.Time(a.clock.Now()),
	}
	if err := a.bindings.Create(ctx, binding); err != nil {
		return nil, err
	}

	if err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		return a.audit(ctx, tx, p, "binding.create", "source", string(packageSourceID), string(plainSourceID))
	}); err != nil {
		// 审计写不进去就把绑定收回：不留「有授权动作但无留痕」的状态。
		if revErr := a.bindings.Invalidate(ctx, binding.ID, "AUDIT_FAILED", domain.Time(a.clock.Now())); revErr != nil {
			a.log.ErrorContext(ctx, "binding compensation failed", "binding", binding.ID, "err", revErr)
		}
		return nil, err
	}
	return &binding, nil
}

// Bindings 列出绑定（含已失效；管理员）。
func (a *App) Bindings(ctx context.Context, p domain.Principal) ([]domain.PreviewBinding, error) {
	if !p.IsAdmin() {
		return nil, domain.ErrForbidden
	}
	if a.bindings == nil {
		return nil, domain.ErrUnsupported
	}
	return a.bindings.List(ctx, 200)
}

// RevokeBinding 主动失效一个绑定（管理员）。重复撤销幂等。
func (a *App) RevokeBinding(ctx context.Context, p domain.Principal, id string) error {
	if !p.IsAdmin() {
		return domain.ErrForbidden
	}
	if a.bindings == nil {
		return domain.ErrUnsupported
	}
	if err := a.bindings.Invalidate(ctx, id, "REVOKED_BY_ADMIN", domain.Time(a.clock.Now())); err != nil {
		return err
	}
	return a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		return a.audit(ctx, tx, p, "binding.revoke", "binding", id, "")
	})
}
