package app

import (
	"context"
	"errors"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Preview 返回已审 IR 与资源清单。
//
// 权限（设计稿 §4.2、§7.2）：
//   - 普通路由：模型必须可见，且版本必须是当前已发布版本。
//   - 管理审核路由（adminRoute=true）：允许读待审版本，但仍必须满足该模型全部受限标签的组要求；
//     管理角色本身不带来读取权。
func (a *App) Preview(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*PreviewBundle, error) {
	var out *PreviewBundle
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		m, err := a.previewModel(ctx, tx, id, rev, adminRoute)
		if err != nil {
			return err
		}
		allowed, err := a.previewAccess(ctx, tx, p, m, rev, adminRoute)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrNotFound
		}
		ir, err := a.preview.IR(ctx, tx, rev)
		if err != nil {
			return err
		}
		arts, err := tx.Artifacts().ListByRevision(ctx, rev)
		if err != nil {
			return err
		}
		out = &PreviewBundle{IR: ir, Resources: arts}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PreviewResource 返回单个已登记资源；未登记或不可见一律 domain.ErrNotFound。
func (a *App) PreviewResource(ctx context.Context, p domain.Principal, id domain.ModelID, rev domain.RevisionID, artifactID string, adminRoute bool) (*PreviewResource, error) {
	var out *PreviewResource
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		m, err := a.previewModel(ctx, tx, id, rev, adminRoute)
		if err != nil {
			return err
		}
		allowed, err := a.previewAccess(ctx, tx, p, m, rev, adminRoute)
		if err != nil {
			return err
		}
		if !allowed {
			return domain.ErrNotFound
		}
		// 交叉校验：资源必须属于该 revision，防止跨模型引用（设计稿 §4.2）。
		//
		// 客户端从 IR 拿到的资源 ID 是逻辑 ID（如 tex_body），而衍生物记录的主键是
		// 「版本 + 逻辑 ID」（见 preview.resourceArtifactID）。因此先按主键直查，
		// 未命中再按逻辑 ID 拼出确定性 ID 复查。
		art, err := tx.Artifacts().Get(ctx, domain.ArtifactID(artifactID))
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			art, err = tx.Artifacts().Get(ctx, domain.ArtifactID(string(rev)+":"+artifactID))
		}
		// art == nil 是端口违约（约定返回 (nil, ErrNotFound)）：这里一并按"不存在"处理，
		// 不把 nil 解引用变成 500。
		if err != nil || art == nil || art.RevisionID != rev {
			return domain.ErrNotFound
		}
		mediaType, data, err := a.preview.Resource(ctx, tx, rev, art.ID)
		if err != nil {
			return err
		}
		out = &PreviewResource{MediaType: mediaType, Digest: art.Digest, Open: func() ([]byte, error) { return data, nil }}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// previewModel 解析预览请求的模型，并**证明 revision 属于该模型**。
//
// 为什么需要这一步：审核预览的路径是 /admin/reviews/{rev}/preview，路径上刻意不出现
// 模型 ID（避免被用来枚举模型），所以用例层必须自己从 revision 反查模型。老实现把这条
// "反查"留成了空模型 ID 直接查库，而 Models().Get(ctx, "") 必然 ErrNotFound ⇒
// 两条审核预览路由**恒 404**（契约写着 200），评审流程只能盲批；连带 previewAccess 的
// "管理权不带来读取权"规则在生产路径上从未被执行。
//
// 绑定校验（rev ∈ model）对**两条路由**都做，不只审核路由：授权判定用的是模型
// （受限标签按模型算），若 rev 可以指向别的模型，就能拿"自己可见的模型 id + 他人隐藏
// 模型的 rev"去读对方 IR——那正是 §4.2 要挡住的事。普通路由本来靠
// "publishedRevisionID == rev" 隐含绑定，这里显式化，避免依赖那一条判据。
func (a *App) previewModel(ctx context.Context, tx Tx, id domain.ModelID,
	rev domain.RevisionID, adminRoute bool) (*domain.Model, error) {
	if rev == "" {
		return nil, domain.ErrNotFound
	}
	rv, err := tx.Revisions().Get(ctx, rev)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	switch {
	case id == "":
		// 只有审核路由允许"只给 revision"（路径上没有模型 ID）。
		if !adminRoute {
			return nil, domain.ErrNotFound
		}
		id = rv.ModelID
	case rv.ModelID != id:
		return nil, domain.ErrNotFound
	}
	m, err := tx.Models().Get(ctx, id)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	return m, nil
}

// previewAccess 是预览读路径的唯一授权点。
func (a *App) previewAccess(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model, rev domain.RevisionID, adminRoute bool) (bool, error) {
	if adminRoute {
		if !p.IsAdmin() {
			return false, nil
		}
		return a.authorizer.VisibleForReview(ctx, tx, p, m)
	}
	visible, err := a.authorizer.Visible(ctx, tx, p, m)
	if err != nil || !visible {
		return false, err
	}
	if m.PublishedRevisionID == "" || m.PublishedRevisionID != rev {
		return false, nil
	}
	return true, nil
}
