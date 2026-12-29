package httpapi

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 管理面列表分页默认值与上限（与 OpenAPI 一致）。
const (
	defaultUserLimit  = 50
	maxUserLimit      = 100
	defaultTagLimit   = 100
	maxTagLimit       = 200
	defaultAuditLimit = 50
	maxAuditLimit     = 200

	minUsernameLen  = 3
	maxUsernameLen  = 128
	minPasswordLen  = 12
	maxPasswordLen  = 512
	maxTagNameLen   = 200
	maxGroupNameLen = 100
	maxRootLabelLen = 200
)

// ---- 根目录 ----

// roots 处理 GET /admin/roots。
func (s *server) roots(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	items, err := s.svc.Roots(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// createRootBody 是 POST /admin/roots 的请求体。
type createRootBody struct {
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	// Trusted 由管理员显式声明：允许在沙箱不可用时解码该根内容。
	Trusted bool `json:"trusted,omitempty"`
}

// createRoot 处理 POST /admin/roots：只登记配置，不提供任意路径浏览。
func (s *server) createRoot(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body createRootBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	var fields []domain.FieldError
	if strings.TrimSpace(body.Path) == "" {
		fields = append(fields, domain.FieldError{Field: "path", Reason: "REQUIRED"})
	}
	if utf8.RuneCountInString(body.Label) > maxRootLabelLen {
		fields = append(fields, domain.FieldError{Field: "label", Reason: "LENGTH"})
	}
	if len(fields) > 0 {
		s.fail(w, r, invalidFields(fields...))
		return
	}
	root, err := s.svc.CreateRoot(r.Context(), *p, body.Path, body.Label, body.Trusted)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, root)
}

// requestScan 处理 POST /admin/roots/{id}/scans：异步入队，返回 202 作业 ID。
func (s *server) requestScan(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	rootID := domain.RootID(r.PathValue("id"))
	if rootID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	accepted, err := s.svc.RequestScan(r.Context(), *p, rootID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if accepted == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusAccepted, accepted)
}

// jobStatus 处理 GET /admin/jobs/{id}。
func (s *server) jobStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.JobID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	job, err := s.svc.Job(r.Context(), *p, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// ---- 账户 ----

// users 处理 GET /admin/users。
func (s *server) users(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, err := queryInt(q, "limit", defaultUserLimit, 1, maxUserLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, next, err := s.svc.Users(r.Context(), *p, q.Get("cursor"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 续页游标走响应头（响应体是冻结的裸数组）；没有这个头表示已到末页。
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// createUser 处理 POST /admin/users。
func (s *server) createUser(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var req app.CreateUserRequest
	if err := s.decodeBody(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validateCreateUser(req); err != nil {
		s.fail(w, r, err)
		return
	}
	user, err := s.svc.CreateUser(r.Context(), *p, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, user)
}

func validateCreateUser(req app.CreateUserRequest) error {
	var fields []domain.FieldError
	if n := utf8.RuneCountInString(req.Username); n < minUsernameLen || n > maxUsernameLen {
		fields = append(fields, domain.FieldError{Field: "username", Reason: "LENGTH"})
	}
	if n := utf8.RuneCountInString(req.Password); n < minPasswordLen || n > maxPasswordLen {
		fields = append(fields, domain.FieldError{Field: "password", Reason: "LENGTH"})
	}
	if !req.Role.Valid() {
		fields = append(fields, domain.FieldError{Field: "role", Reason: "ENUM"})
	}
	if len(fields) > 0 {
		return invalidFields(fields...)
	}
	return nil
}

// updateUser 处理 PATCH /admin/users/{id}：带 expectedRowVersion 做 412。
func (s *server) updateUser(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.UserID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var req app.UpdateUserRequest
	if err := s.decodeBody(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validateUpdateUser(req); err != nil {
		s.fail(w, r, err)
		return
	}
	user, err := s.svc.UpdateUser(r.Context(), *p, id, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, user)
}

func validateUpdateUser(req app.UpdateUserRequest) error {
	var fields []domain.FieldError
	if req.ExpectedRowVersion < 0 {
		fields = append(fields, domain.FieldError{Field: "expectedRowVersion", Reason: "RANGE"})
	}
	if req.Role != nil && !req.Role.Valid() {
		fields = append(fields, domain.FieldError{Field: "role", Reason: "ENUM"})
	}
	if req.Password != nil {
		if n := utf8.RuneCountInString(*req.Password); n < minPasswordLen || n > maxPasswordLen {
			fields = append(fields, domain.FieldError{Field: "password", Reason: "LENGTH"})
		}
	}
	if len(fields) > 0 {
		return invalidFields(fields...)
	}
	return nil
}

// ---- 组 ----

// groups 处理 GET /admin/groups。
func (s *server) groups(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	items, err := s.svc.Groups(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// createGroupBody 是 POST /admin/groups 的请求体。
type createGroupBody struct {
	Name string `json:"name"`
}

// createGroup 处理 POST /admin/groups。
func (s *server) createGroup(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body createGroupBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if n := utf8.RuneCountInString(strings.TrimSpace(body.Name)); n < 1 || n > maxGroupNameLen {
		s.fail(w, r, invalid("name", "LENGTH"))
		return
	}
	group, err := s.svc.CreateGroup(r.Context(), *p, body.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, group)
}

// setMembersBody 是 PUT /admin/groups/{id}/members 的请求体（整体替换）。
// 用指针区分「未提供」与「空数组」：未提供是 422，空数组是合法清空。
type setMembersBody struct {
	UserIDs *[]domain.UserID `json:"userIds"`
}

// setGroupMembers 处理 PUT /admin/groups/{id}/members。
func (s *server) setGroupMembers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.GroupID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var body setMembersBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if body.UserIDs == nil {
		s.fail(w, r, invalid("userIds", "REQUIRED"))
		return
	}
	if err := s.svc.SetGroupMembers(r.Context(), *p, id, nonNil(*body.UserIDs)); err != nil {
		s.fail(w, r, err)
		return
	}
	writeNoContent(w)
}

// groupMembers 处理 GET /admin/groups/{id}/members：回显组成员 ID。
//
// 只回 ID 不回用户名：管理页已经加载了用户列表，由它自己映射名字；服务端多回一份
// 用户的对象没有信息增量，却多一份"两份用户名不一致"的可能。
func (s *server) groupMembers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.GroupID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	members, err := s.svc.GroupMembers(r.Context(), *p, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		UserIDs []domain.UserID `json:"userIds"`
	}{UserIDs: nonNil(members)})
}

// ---- 标签与策略 ----

// tags 处理 GET /admin/tags。
func (s *server) tags(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, err := queryInt(q, "limit", defaultTagLimit, 1, maxTagLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var typ *domain.TagType
	if raw := strings.TrimSpace(q.Get("type")); raw != "" {
		t := domain.TagType(raw)
		if !t.Valid() {
			s.fail(w, r, invalid("type", "ENUM"))
			return
		}
		typ = &t
	}
	items, err := s.svc.Tags(r.Context(), *p, typ, q.Get("cursor"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// createTagBody 是 POST /admin/tags 的请求体。
type createTagBody struct {
	Type domain.TagType `json:"type"`
	Name string         `json:"name"`
}

// createTag 处理 POST /admin/tags。
func (s *server) createTag(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body createTagBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	var fields []domain.FieldError
	if !body.Type.Valid() {
		fields = append(fields, domain.FieldError{Field: "type", Reason: "ENUM"})
	}
	if n := utf8.RuneCountInString(strings.TrimSpace(body.Name)); n < 1 || n > maxTagNameLen {
		fields = append(fields, domain.FieldError{Field: "name", Reason: "LENGTH"})
	}
	if len(fields) > 0 {
		s.fail(w, r, invalidFields(fields...))
		return
	}
	tag, err := s.svc.CreateTag(r.Context(), *p, body.Type, body.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, tag)
}

// policies 处理 GET /admin/tag-policies。
func (s *server) policies(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	items, err := s.svc.Policies(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]tagPolicyDTO, 0, len(items))
	for _, item := range items {
		out = append(out, policyDTO(item))
	}
	writeJSON(w, http.StatusOK, out)
}

// policyImpact 处理 GET /admin/tag-policies/{tagId}：只统计调用方可见部分。
func (s *server) policyImpact(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	tagID := domain.TagID(r.PathValue("tagId"))
	if tagID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	impact, err := s.svc.PolicyImpact(r.Context(), *p, tagID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, impact)
}

// setPolicyBody 是 PUT /admin/tag-policies/{tagId} 的请求体。
// 空数组是合法值（＝任何人都不可读），所以用指针区分「未提供」。
type setPolicyBody struct {
	GroupIDs *[]domain.GroupID `json:"groupIds"`
}

// setPolicy 处理 PUT /admin/tag-policies/{tagId}：整体替换允许组。
// If-Match 在 OpenAPI 中是可选头；提供时必须能解析出该标签的版本。
func (s *server) setPolicy(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	tagID := domain.TagID(r.PathValue("tagId"))
	if tagID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	// If-Match 是可选头：没带 = nil（无条件覆盖），带了 = 期望的当前版本。
	// 两者必须区分：版本 0 是"我认为这条策略还不存在"，与"没带条件"不是一回事。
	var expected *int64
	if raw := strings.TrimSpace(r.Header.Get("If-Match")); raw != "" {
		version, err := parseIfMatch(raw, etagPolicy, string(tagID))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		expected = &version
	}
	var body setPolicyBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if body.GroupIDs == nil {
		s.fail(w, r, invalid("groupIds", "REQUIRED"))
		return
	}
	if err := s.svc.SetPolicy(r.Context(), *p, tagID, nonNil(*body.GroupIDs), expected); err != nil {
		s.fail(w, r, err)
		return
	}
	writeNoContent(w)
}

// audit 处理 GET /admin/audit：内容裁剪由用例层完成。
func (s *server) audit(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, err := queryInt(q, "limit", defaultAuditLimit, 1, maxAuditLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, next, err := s.svc.Audit(r.Context(), *p, domain.AuditFilter{
		Action:     q.Get("action"),
		ObjectType: q.Get("objectType"),
		ObjectID:   q.Get("objectId"),
		AfterID:    domain.AuditEventID(q.Get("cursor")),
		Limit:      limit,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 续页游标走响应头（响应体是冻结的裸数组）；没有这个头表示已到末页。
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// renameTagBody 是 PATCH /admin/tags/{id} 的请求体。
type renameTagBody struct {
	Name string `json:"name"`
}

// renameTag 处理 PATCH /admin/tags/{id}：重命名标签（管理员）。
//
// 别名与合并关系属受控字段（设计稿 §4.2），因此本接口只允许管理员调用，
// 且用例层会递增目录代次使旧游标失效。
func (s *server) renameTag(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.TagID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var body renameTagBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if n := utf8.RuneCountInString(strings.TrimSpace(body.Name)); n < 1 || n > maxTagNameLen {
		s.fail(w, r, invalid("name", "LENGTH"))
		return
	}
	if err := s.svc.RenameTag(r.Context(), *p, id, body.Name); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mergeTagsBody 是 POST /admin/tags/merge 的请求体。
type mergeTagsBody struct {
	From domain.TagID `json:"from"`
	Into domain.TagID `json:"into"`
}

// mergeTags 处理 POST /admin/tags/merge：把 from 的引用合并到 into（管理员）。
func (s *server) mergeTags(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body mergeTagsBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	var fields []domain.FieldError
	if body.From == "" {
		fields = append(fields, domain.FieldError{Field: "from", Reason: "REQUIRED"})
	}
	if body.Into == "" {
		fields = append(fields, domain.FieldError{Field: "into", Reason: "REQUIRED"})
	}
	if len(fields) > 0 {
		s.fail(w, r, invalidFields(fields...))
		return
	}
	if err := s.svc.MergeTags(r.Context(), *p, body.From, body.Into); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rootSettingsBody 是 PATCH /admin/roots/{id} 的请求体。
//
// 三个字段都可选，但至少要给一个；同时给多个就都改（各自写一条审计）。
type rootSettingsBody struct {
	Trusted      *bool `json:"trusted"`
	FilenameTags *bool `json:"filenameTags"`
	// DownloadEnabled 是该根的原包下载开关（全局开关之外的第二道收紧）。
	//
	// 默认 true = 不额外限制，所以"关闭"永远是显式的管理员动作；真正的总开关是
	// 配置里的 AllowPackageDownload（默认关），两处都允许才放行（设计稿 §6）。
	DownloadEnabled *bool `json:"downloadEnabled"`
}

// patchRoot 处理 PATCH /admin/roots/{id}：变更根目录的可信标记、文件名同步开关与下载开关（管理员）。
//
// 三件事都是安全/破坏性相关的授权，用例层都会写审计，前端与会话无法绕过。
func (s *server) patchRoot(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.RootID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var body rootSettingsBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if body.Trusted == nil && body.FilenameTags == nil && body.DownloadEnabled == nil {
		// 三个字段都缺：报 body 而不是某个具体字段——现在没有"隐式必填"的那一个了。
		s.fail(w, r, invalid("body", "REQUIRED"))
		return
	}
	if body.Trusted != nil {
		if err := s.svc.SetRootTrusted(r.Context(), *p, id, *body.Trusted); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if body.FilenameTags != nil {
		if err := s.svc.SetRootFilenameTags(r.Context(), *p, id, *body.FilenameTags); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if body.DownloadEnabled != nil {
		if err := s.svc.SetRootDownloadEnabled(r.Context(), *p, id, *body.DownloadEnabled); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
