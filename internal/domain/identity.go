package domain

import "time"

// User 是账户。PasswordHash 永不离开身份层。
type User struct {
	ID           UserID    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Role         Role      `json:"role"`
	Active       bool      `json:"active"`
	RowVersion   int64     `json:"rowVersion"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Group 是用户组，是多用户组的成员身份来源。
type Group struct {
	ID        GroupID   `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// Session 的令牌只以摘要形式持久化；明文只经 Cookie 传给浏览器。
type Session struct {
	TokenHash  []byte    `json:"-"`
	UserID     UserID    `json:"userId"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
}

// Principal 是认证中间件构造的调用主体。只能来自服务端认证，不能由请求体指定。
type Principal struct {
	UserID   UserID    `json:"userId"`
	Username string    `json:"username"`
	Role     Role      `json:"role"`
	Active   bool      `json:"active"`
	Groups   []GroupID `json:"groups"`
	// PolicyEpoch 是解析主体时的策略代次，用于游标与 SSE 失效判断。
	PolicyEpoch int64 `json:"policyEpoch"`
}

// IsAdmin 报告主体是否具备管理员角色。管理权不等于受限资产读取权。
func (p Principal) IsAdmin() bool { return p.Role == RoleAdmin }

// IsEditor 报告主体是否能编辑普通字段。
func (p Principal) IsEditor() bool { return p.Role == RoleEditor || p.Role == RoleAdmin }

// HasGroup 报告主体是否属于给定组。
func (p Principal) HasGroup(g GroupID) bool {
	for _, x := range p.Groups {
		if x == g {
			return true
		}
	}
	return false
}

// TagPolicy 是受限标签的允许组集合；空集合表示任何人都不可读。
type TagPolicy struct {
	TagID     TagID     `json:"tagId"`
	GroupIDs  []GroupID `json:"groupIds"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// VisibilityFilter 是可见集查询谓词：由 policy 解析，由持久层组装为 SQL。
//
// 语义（设计稿 §4.2）：
//
//	可读 = 已认证且有效 AND 已发布且来源 active
//	       AND 对模型每个受限标签 t：groups(p) ∩ allowed(t) ≠ ∅
//
// 空 AllowedGroups 的受限标签使模型对所有人不可见。
type VisibilityFilter struct {
	UserID        UserID    `json:"userId"`
	Role          Role      `json:"role"`
	GroupIDs      []GroupID `json:"groupIds"`
	PolicyEpoch   int64     `json:"policyEpoch"`
	CatalogEpoch  int64     `json:"catalogEpoch"`
}

// RestrictedGroups 返回 tagID 的允许组集合，以及该标签是否为受限标签。
func (f VisibilityFilter) RestrictedGroups(policies map[TagID][]GroupID, tagID TagID) (groups []GroupID, restricted bool) {
	groups, restricted = policies[tagID]
	return groups, restricted
}

// CanReadTag 报告主体是否满足某个受限标签的组要求。
func (f VisibilityFilter) CanReadTag(allowed []GroupID) bool {
	if len(allowed) == 0 {
		return false
	}
	for _, a := range allowed {
		for _, g := range f.GroupIDs {
			if a == g {
				return true
			}
		}
	}
	return false
}

// Decision 是单条资源判定结果。
type Decision struct {
	Allowed bool
	Reason  string
}

// AuditEvent 记录操作者、动作、对象 ID 与最少必要信息（不含 token、路径、资产正文）。
type AuditEvent struct {
	ID          AuditEventID `json:"id"`
	ActorUserID UserID       `json:"actorUserId,omitempty"`
	Action      string       `json:"action"`
	ObjectType  string       `json:"objectType"`
	ObjectID    string       `json:"objectId"`
	Detail      string       `json:"detail,omitempty"`
	At          time.Time    `json:"at"`
}

// AuditFilter 是审计查询条件。
type AuditFilter struct {
	Action     string
	ObjectType string
	ObjectID   string
	Since      *time.Time
	Until      *time.Time
	AfterID    AuditEventID
	Limit      int
}
