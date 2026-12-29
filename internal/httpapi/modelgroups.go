package httpapi

// 模型组管理端点（ADR 0003 §5.1 / 设计稿 §5.1、§5.3）。
//
// 路径是 /admin/model-groups，**不是** /admin/groups：后者三个操作已经是 ACL 用户组
// （GET 列表、POST 建组、PUT members 整体替换成员），值类型也不同
// （domain.ModelGroup vs domain.Group）。同一路径段同时表示两种资源，
// 会让"改哪一份契约"变成猜谜，也会让前端的两套类型撞在同一个 URL 上。
//
// 权限与存在性判定一律在用例层，handler 只翻译入参形状：
//   - 非管理员（列表）/ 非编辑者（并入、拆出、改名）→ 403；
//   - 组不存在或对主体全不可见 → 404（不泄露存在性）；
//   - 并入导致同组重复版本号 → 409 DUPLICATE_VERSION（由 mergeGroup 补具体码）。

import (
	"net/http"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// listModelGroups 处理 GET /admin/model-groups。
//
// 该视图不做可见性收敛（MemberCount 是组内全量成员数），因此仅管理员可用；
// 编辑者需要的版本信息走 GET /models/{id}/versions（那条带可见性）。
func (s *server) listModelGroups(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	groups, err := s.svc.ListGroups(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(groups))
}

// renameModelGroupBody 是 PATCH /admin/model-groups/{id} 的请求体。
//
// 用指针区分"未提供"与"给了空串"：未提供是形状错误（422），空串是语义错误
// （用例层判"标题不能为空"，同为 422 但细节不同）。
type renameModelGroupBody struct {
	Title *string `json:"title"`
}

// renameModelGroup 处理 PATCH /admin/model-groups/{id}：改组标题（成功即 manual=1）。
func (s *server) renameModelGroup(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelGroupID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var body renameModelGroupBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if body.Title == nil {
		s.fail(w, r, invalid("title", "REQUIRED"))
		return
	}
	// 空白/超长由用例层判定（app.maxGroupTitleRunes），这里不重复一份上限常量：
	// 两处上限迟早分叉，而 422 的对外形状完全一致。
	if err := s.svc.RenameGroup(r.Context(), *p, id, *body.Title); err != nil {
		s.fail(w, r, err)
		return
	}
	writeNoContent(w)
}

// modelGroupMembersBody 是并入 / 拆出的共用请求体。
//
// 缺失 modelIds（nil）是形状错误；空数组是合法的"什么都不做"（用例层按空操作返回 nil，
// 不建组、不写审计），所以必须用指针区分二者。
type modelGroupMembersBody struct {
	ModelIDs *[]domain.ModelID `json:"modelIds"`
}

// decodeModelGroupMembers 解析并入 / 拆出的共用请求体并做形状校验。
func (s *server) decodeModelGroupMembers(w http.ResponseWriter, r *http.Request) ([]domain.ModelID, error) {
	var body modelGroupMembersBody
	if err := s.decodeBody(w, r, &body); err != nil {
		return nil, err
	}
	if body.ModelIDs == nil {
		return nil, invalid("modelIds", "REQUIRED")
	}
	return nonNil(*body.ModelIDs), nil
}

// mergeModelGroup 处理 POST /admin/model-groups/{id}/members：人工并入（置 group_locked）。
func (s *server) mergeModelGroup(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelGroupID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	modelIDs, err := s.decodeModelGroupMembers(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.svc.MergeGroup(r.Context(), *p, id, modelIDs); err != nil {
		// 不做宽匹配：具体码由用例层给出（重复版本号 → domain.ErrDuplicateVersion，
		// 其余冲突 → 通用 CONFLICT），handler 原样交给 classify 翻译。
		// 在这里按 errors.Is(err, domain.ErrConflict) 改码，会把 MergeGroup 将来
		// 新增的任何冲突都误报成"版本号重复"。
		s.fail(w, r, err)
		return
	}
	writeNoContent(w)
}

// splitModelGroup 处理 POST /admin/model-groups/{id}/split：人工拆出到新组。
func (s *server) splitModelGroup(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelGroupID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	modelIDs, err := s.decodeModelGroupMembers(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.svc.SplitGroup(r.Context(), *p, id, modelIDs); err != nil {
		// 这里的 ErrConflict 是"要拆的模型不属于该组"（用例层判定），
		// 与 DUPLICATE_VERSION 不是一回事：前端处置是刷新组列表，不是改版本号。
		s.fail(w, r, err)
		return
	}
	writeNoContent(w)
}
