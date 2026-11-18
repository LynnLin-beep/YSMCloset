package app

import (
	"context"
	"errors"

	"github.com/ysm-model-manager/ymm/internal/domain"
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
		m, err := tx.Models().Get(ctx, id)
		if err != nil {
			return domain.ErrNotFound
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
		m, err := tx.Models().Get(ctx, id)
		if err != nil {
			return domain.ErrNotFound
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
		if err != nil || art.RevisionID != rev {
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
