package catalog

import (
	"context"
	"errors"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// DefaultVisibility 是未注入 ModelVisibility 时的兜底判定。
//
// 它只使用冻结的 domain.VisibilityFilter 语义，不新增授权规则：
//
//	可读 = 主体有效 AND 已发布 AND 来源 active
//	       AND 对模型每个受限标签 t：groups(p) ∩ allowed(t) ≠ ∅
//
// 空允许集合恒拒绝；无策略标签不加限制；管理员角色不带来受限资产读取权。
// 任何无法判定的情况（来源记录缺失、状态未知、标签策略读取失败）都按不可见处理。
type DefaultVisibility struct{}

// Visible 实现 ModelVisibility。
func (DefaultVisibility) Visible(ctx context.Context, tx app.Tx, p domain.Principal, m *domain.Model) (bool, error) {
	if m == nil || !p.Active {
		return false, nil
	}
	// 只有已发布模型对外可读（待审/拒绝/失效来源均不可读）。
	if m.State != domain.ModelPublished {
		return false, nil
	}

	src, err := tx.Sources().Get(ctx, m.SourceID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return false, nil
		}
		// 读失败不等于可见：错误上抛，由调用方决定响应。
		return false, err
	}
	if src == nil {
		return false, nil
	}
	if src.Status != domain.SourceActive {
		return false, nil
	}

	tags, err := tx.Models().TagsForModel(ctx, m.ID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if len(tags) == 0 {
		return true, nil
	}

	policies, err := tx.Policies().All(ctx)
	if err != nil {
		return false, err
	}
	allowed := make(map[domain.TagID][]domain.GroupID, len(policies))
	for _, pol := range policies {
		allowed[pol.TagID] = pol.GroupIDs
	}

	vis := domain.VisibilityFilter{
		UserID:      p.UserID,
		Role:        p.Role,
		GroupIDs:    p.Groups,
		PolicyEpoch: p.PolicyEpoch,
	}
	for _, tag := range tags {
		groups, restricted := vis.RestrictedGroups(allowed, tag.ID)
		if !restricted {
			continue
		}
		if !vis.CanReadTag(groups) {
			return false, nil
		}
	}
	return true, nil
}
