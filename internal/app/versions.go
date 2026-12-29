package app

// 版本列表用例（ADR 0003 §4、设计稿 §5.1/§5.2）。
//
// 版本 = 组内的一条 models 记录（可独立预览/下载），不是 revision。
// 本用例只做两件事：解析可见集、把"不可见"统一收敛成 404；
// 排序（version_sort DESC, updated_at DESC, id ASC）与 IsCurrent 由仓储按 modelID 计算
// （见 ModelRepo.Versions 的端口注释），上层不重新排序——否则两处口径迟早分叉。

import (
	"context"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Versions 返回同组内当前主体可见的版本（按版本号降序）。
//
// 不可见版本不出现——与详情一致：不可见 = 不存在。
//
// 为什么先 Detail 再 Versions：仓储的 Versions 对"目标版本不可见"返回空列表，
// 若直接返回，调用方会拿到 200 + 空数组，与"这个模型不存在"无法区分；
// 而组内其它可见版本一旦被列出，"组"就成了推断不可见模型存在的侧信道。
// 因此这里用 Detail 做存在性 + 可见性判定（失败即 domain.ErrNotFound），再取版本。
func (a *App) Versions(ctx context.Context, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	var out []domain.ModelVersion
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		versions, err := loadVisibleVersions(ctx, tx, vis, modelID)
		if err != nil {
			return err
		}
		out = versions
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadVisibleVersions 是 Versions 用例与详情（ModelDetail）共用的一次取版本。
//
// 抽出来是为了让两条读路径用同一份"可见性先于收敛"的判定：详情页的 versions[]
// 与 GET /models/{id}/versions 必须同构（设计稿 §5.2），分别实现必然漂移。
func loadVisibleVersions(ctx context.Context, tx Tx, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	// Detail 已内含"不存在与不可见同形"的判定：失败即 404，不额外分类。
	if _, err := tx.Models().Detail(ctx, vis, modelID); err != nil {
		return nil, err
	}
	return tx.Models().Versions(ctx, vis, modelID)
}
