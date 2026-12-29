package httpapi

import (
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件集中做 DTO 归一。
//
// 领域类型（internal/domain）的 JSON 标签已与 api/openapi.yaml 的 schema 逐字段对齐，
// 因此响应体直接复用领域类型，只在三处做转换：
//  1. 契约里 required 的数组字段不允许出现 null（Go nil slice 会序列化成 null）；
//  2. app.Account 的字段类型未导出，只能显式投影；
//  3. tagPolicyDTO 需要下发 If-Match 用的 version（时间戳经 JSON 往返会被客户端截断）。

// accountDTO 是 GET /me 与登录成功后的 Account（字段类型未导出，须投影）。
type accountDTO struct {
	User        accountUserDTO    `json:"user"`
	Groups      []accountGroupDTO `json:"groups"`
	PolicyEpoch int64             `json:"policyEpoch"`
}

type accountUserDTO struct {
	ID       domain.UserID `json:"id"`
	Username string        `json:"username"`
	Role     domain.Role   `json:"role"`
	Active   bool          `json:"active"`
}

type accountGroupDTO struct {
	ID   domain.GroupID `json:"id"`
	Name string         `json:"name"`
}

// toAccount 把用例层 Account 投影为契约 DTO，并保证 groups 是数组而非 null。
func toAccount(a *app.Account) accountDTO {
	if a == nil {
		return accountDTO{Groups: []accountGroupDTO{}}
	}
	out := accountDTO{
		User: accountUserDTO{
			ID:       a.User.ID,
			Username: a.User.Username,
			Role:     a.User.Role,
			Active:   a.User.Active,
		},
		Groups:      make([]accountGroupDTO, 0, len(a.Groups)),
		PolicyEpoch: a.PolicyEpoch,
	}
	for _, g := range a.Groups {
		out.Groups = append(out.Groups, accountGroupDTO{ID: g.ID, Name: g.Name})
	}
	return out
}

// nonNil 让 required 数组字段在空集合时序列化为 []（而不是 null）。
func nonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// normalizeSearchPage 就地归一检索结果：items 与五个分面都必须是数组。
func normalizeSearchPage(page *domain.SearchResult) *domain.SearchResult {
	if page == nil {
		page = &domain.SearchResult{}
	}
	page.Items = nonNil(page.Items)
	for i := range page.Items {
		page.Items[i].Tags = nonNil(page.Items[i].Tags)
	}
	page.Facets.Author = nonNil(page.Facets.Author)
	page.Facets.Work = nonNil(page.Facets.Work)
	page.Facets.Character = nonNil(page.Facets.Character)
	page.Facets.Rating = nonNil(page.Facets.Rating)
	page.Facets.Custom = nonNil(page.Facets.Custom)
	return page
}

// normalizeModelDetail 保证 tags 是数组（diagnostics 有 omitempty，可缺省）。
func normalizeModelDetail(d *domain.ModelDetail) *domain.ModelDetail {
	if d == nil {
		return &domain.ModelDetail{}
	}
	d.Tags = nonNil(d.Tags)
	return d
}

// tagPolicyDTO 是 tag_policies 的线上形状。
//
// 比 domain.TagPolicy 多一个 version：If-Match 的版本号是**微秒整数**，而 updatedAt 经
// JSON 往返会被客户端截断（JS Date 只有毫秒精度），直接拿 updatedAt 拼 ETag 会永远 412。
// 因此版本号必须显式下发，客户端原样回传。
type tagPolicyDTO struct {
	TagID     domain.TagID     `json:"tagId"`
	GroupIDs  []domain.GroupID `json:"groupIds"`
	UpdatedAt time.Time        `json:"updatedAt"`
	// Version 是 If-Match 用的版本号（updated_at 的微秒值）；0 表示"策略还不存在"。
	Version int64 `json:"version"`
}

// policyDTO 把领域模型转成线上形状（groupIds 保证是数组：空集合 = 任何人都不可读）。
func policyDTO(p domain.TagPolicy) tagPolicyDTO {
	return tagPolicyDTO{
		TagID:     p.TagID,
		GroupIDs:  nonNil(p.GroupIDs),
		UpdatedAt: p.UpdatedAt,
		Version:   p.UpdatedAt.UnixMicro(),
	}
}
