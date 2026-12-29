// Package policy 实现 YSMCloset 的授权判定：可见集解析（Resolve）与单条资源判定（Check）。
//
// 唯一授权口径（设计稿 §4.2，与 Global Constraints 一致）：
//
//	可读(u,m) = 已认证且账户有效
//	            AND m.state = published AND source.status = active
//	            AND ∀ 受限标签 t ∈ tags(m): groups(u) ∩ allowed(t) ≠ ∅
//
// 其中「受限标签」= 存在 tag_policies 行的标签；空 allowed(t) 使模型对所有人不可读；
// 无策略标签不增加限制。管理员角色**不**带来受限资产读取权。
//
// 本包只做判定，不拼 SQL：可见性谓词的唯一实现点是
// internal/persistence/sqlite/visibility.go（由 Resolve 产出的 VisibilityFilter 驱动）。
package policy

import (
	"context"
	"errors"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 稳定的判定理由码。httpapi 与审计只依赖这些字面量，不解析文本。
const (
	// ReasonAllowed 表示判定通过。
	ReasonAllowed = "ALLOWED"
	// ReasonNotAuthenticated 表示主体没有用户身份（未登录）。
	ReasonNotAuthenticated = "NOT_AUTHENTICATED"
	// ReasonAccountInactive 表示账户已禁用。
	ReasonAccountInactive = "ACCOUNT_INACTIVE"
	// ReasonModelMissing 表示没有可判定的模型（调用方传了 nil）。
	ReasonModelMissing = "MODEL_MISSING"
	// ReasonNotPublished 表示模型未处于已发布状态。
	ReasonNotPublished = "NOT_PUBLISHED"
	// ReasonSourceMissing 表示来源缺失、未激活或已停止发布。
	ReasonSourceMissing = "SOURCE_MISSING"
	// ReasonTagGroupUnmet 表示主体缺少某个受限标签的允许组。
	ReasonTagGroupUnmet = "TAG_GROUP_UNMET"
	// ReasonLookupFailed 表示仓储读取失败；判定失败关闭（拒绝）。
	ReasonLookupFailed = "LOOKUP_FAILED"
	// ReasonTagRestricted 表示受限标签不能经普通编辑路径修改（须走审核用例）。
	ReasonTagRestricted = "TAG_RESTRICTED"
	// ReasonTagUnknown 表示入参标签 ID 为空（调用方未解析/校验标签）。
	ReasonTagUnknown = "TAG_UNKNOWN"
	// ReasonRoleInsufficient 表示角色不具备编辑权限。
	ReasonRoleInsufficient = "ROLE_INSUFFICIENT"
)

// Evaluator 是无状态授权判定器，可安全并发使用。
type Evaluator struct {
	// clock 供后续策略写入用例（Set/Delete 的时间戳）使用；判定本身不依赖时间。
	clock app.Clock
}

// New 构造授权判定器。clock 可为 nil（判定不使用时间）。
func New(clock app.Clock) *Evaluator { return &Evaluator{clock: clock} }

// Clock 返回注入的时钟（可能为 nil）。
func (e *Evaluator) Clock() app.Clock { return e.clock }

// Resolve 构造可见集谓词：读取用户组与两份代次（策略、目录）。
//
// 调用方必须在同一事务快照内使用返回的 filter 完成查询，否则「先判定后
// 跨事务读取」会重新引入泄漏（设计稿 §10）。
//
// 注意：冻结的 domain.VisibilityFilter 没有策略字段——受限标签的允许组由
// persistence 的 visibility.go 直接读 tag_policies 组装 SQL。需要与过滤器
// 同一快照的策略列表时，用 ResolveWithPolicies。
func (e *Evaluator) Resolve(ctx context.Context, tx app.Tx, p domain.Principal) (domain.VisibilityFilter, error) {
	groups, err := tx.Identities().GroupsOfUser(ctx, p.UserID)
	if err != nil {
		return domain.VisibilityFilter{}, err
	}
	policyEpoch, catalogEpoch, err := tx.Settings().Epochs(ctx)
	if err != nil {
		return domain.VisibilityFilter{}, err
	}

	return domain.VisibilityFilter{
		UserID:       p.UserID,
		Role:         p.Role,
		GroupIDs:     normalizeGroups(groups),
		PolicyEpoch:  policyEpoch,
		CatalogEpoch: catalogEpoch,
	}, nil
}

// ResolveWithPolicies 与 Resolve 相同，但在同一事务快照内一并返回全部
// tag_policies。需要显式传入 Check 做单条判定时用它，避免两次快照不一致。
func (e *Evaluator) ResolveWithPolicies(ctx context.Context, tx app.Tx, p domain.Principal) (domain.VisibilityFilter, []domain.TagPolicy, error) {
	filter, err := e.Resolve(ctx, tx, p)
	if err != nil {
		return domain.VisibilityFilter{}, nil, err
	}
	policies, err := tx.Policies().All(ctx)
	if err != nil {
		return domain.VisibilityFilter{}, nil, err
	}
	return filter, policies, nil
}

// Check 对单个模型做完整可读判定。
//
// tags 是该模型的全部标签，policies 是调用方在同一事务内读到的全部策略；
// policies 传 nil 时 Check 自行从 tx 读取（仍是同一快照）。
// 返回值失败关闭：任何仓储错误都返回拒绝 + ReasonLookupFailed，不返回 error。
func (e *Evaluator) Check(ctx context.Context, tx app.Tx, p domain.Principal, model *domain.Model, tags []domain.Tag, policies []domain.TagPolicy) domain.Decision {
	if d := checkPrincipal(p); !d.Allowed {
		return d
	}
	if model == nil {
		return deny(ReasonModelMissing)
	}
	if model.State != domain.ModelPublished {
		return deny(ReasonNotPublished)
	}
	if d := checkSource(ctx, tx, model); !d.Allowed {
		return d
	}

	allowed, err := allowedGroupsPerTag(ctx, tx, policies)
	if err != nil {
		return deny(ReasonLookupFailed)
	}

	groups := domain.VisibilityFilter{UserID: p.UserID, Role: p.Role, GroupIDs: p.Groups}
	for _, t := range tags {
		permitted, restricted := groups.RestrictedGroups(allowed, t.ID)
		if !restricted {
			// 无策略标签不增加限制。
			continue
		}
		if !groups.CanReadTag(permitted) {
			return deny(ReasonTagGroupUnmet)
		}
	}

	return domain.Decision{Allowed: true, Reason: ReasonAllowed}
}

// CheckTagEditable 判定某个标签能否经「普通元数据编辑」路径修改。
//
// 规则：非受限标签需要 editor/admin 角色；受限标签（存在 tag_policies 行）
// 对任何角色都不可经普通编辑修改——它只能由管理员在审核用例里变更
// （设计稿 §4.2「编辑受控标签…只允许管理员审核操作」）。
func (e *Evaluator) CheckTagEditable(ctx context.Context, tx app.Tx, p domain.Principal, tagID domain.TagID) domain.Decision {
	if d := checkPrincipal(p); !d.Allowed {
		return d
	}
	if !p.IsEditor() {
		return deny(ReasonRoleInsufficient)
	}
	if tagID == "" {
		return deny(ReasonTagUnknown)
	}

	_, err := tx.Policies().ForTag(ctx, tagID)
	switch {
	case err == nil:
		return deny(ReasonTagRestricted)
	case errors.Is(err, domain.ErrNotFound):
		return domain.Decision{Allowed: true, Reason: ReasonAllowed}
	default:
		return deny(ReasonLookupFailed)
	}
}

// CheckTagsEditable 是批量的 CheckTagEditable：任一标签被拒即整批拒绝
// （批量打标必须原子生效或整批失败）。
func (e *Evaluator) CheckTagsEditable(ctx context.Context, tx app.Tx, p domain.Principal, tagIDs []domain.TagID) domain.Decision {
	if d := checkPrincipal(p); !d.Allowed {
		return d
	}
	if !p.IsEditor() {
		return deny(ReasonRoleInsufficient)
	}
	for _, id := range tagIDs {
		if d := e.CheckTagEditable(ctx, tx, p, id); !d.Allowed {
			return d
		}
	}
	return domain.Decision{Allowed: true, Reason: ReasonAllowed}
}

// checkPrincipal 覆盖「已认证且账户有效」这一首要条件。
func checkPrincipal(p domain.Principal) domain.Decision {
	if p.UserID == "" {
		return deny(ReasonNotAuthenticated)
	}
	if !p.Active {
		return deny(ReasonAccountInactive)
	}
	return domain.Decision{Allowed: true, Reason: ReasonAllowed}
}

// checkSource 要求模型来源存在且处于 active：来源缺失/待定/失效都停止发布旧预览。
func checkSource(ctx context.Context, tx app.Tx, model *domain.Model) domain.Decision {
	if model.SourceID == "" {
		return deny(ReasonSourceMissing)
	}

	source, err := tx.Sources().Get(ctx, model.SourceID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return deny(ReasonSourceMissing)
	case err != nil:
		return deny(ReasonLookupFailed)
	case source == nil:
		return deny(ReasonSourceMissing)
	case source.Status != domain.SourceActive:
		return deny(ReasonSourceMissing)
	}
	return domain.Decision{Allowed: true, Reason: ReasonAllowed}
}

// allowedGroupsPerTag 返回 tagID → 允许组集合；policies 为 nil 时从 tx 读取。
func allowedGroupsPerTag(ctx context.Context, tx app.Tx, policies []domain.TagPolicy) (map[domain.TagID][]domain.GroupID, error) {
	if policies == nil {
		loaded, err := tx.Policies().All(ctx)
		if err != nil {
			return nil, err
		}
		policies = loaded
	}

	allowed := make(map[domain.TagID][]domain.GroupID, len(policies))
	for _, p := range policies {
		allowed[p.TagID] = p.GroupIDs
	}
	return allowed, nil
}

func deny(reason string) domain.Decision {
	return domain.Decision{Allowed: false, Reason: reason}
}

func normalizeGroups(groups []domain.GroupID) []domain.GroupID {
	if groups == nil {
		return []domain.GroupID{}
	}
	return groups
}
