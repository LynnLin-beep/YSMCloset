package httpapi

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 审核队列分页默认值（与 OpenAPI 一致）。
const (
	defaultReviewLimit = 20
	maxReviewLimit     = 100
	maxReviewReason    = 1000
)

// reviews 处理 GET /admin/reviews：待审队列。
//
// 脱敏由用例层决定（Redacted 字段）：管理员无相应组时只拿到不透明任务 ID 与状态，
// 本层不做任何「按角色补全」的判断。
func (s *server) reviews(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, err := queryInt(q, "limit", defaultReviewLimit, 1, maxReviewLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, next, err := s.svc.Reviews(r.Context(), *p, q.Get("cursor"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 续页游标走响应头而不是包一层对象：响应体是**冻结的**裸数组，包对象是破坏性变更。
	// 头是可加的，老客户端忽略它即可；新客户端拿它换下一页。
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// reviewDecisionBody 是 PATCH /admin/reviews/{rev} 的请求体。
type reviewDecisionBody struct {
	Approve     bool          `json:"approve"`
	Reason      string        `json:"reason,omitempty"`
	RatingTagID *domain.TagID `json:"ratingTagId,omitempty"`
}

// decideReview 处理管理员审核结论：If-Match 绑定版本 row_version。
//
// 「批准必须给年龄分级」由用例层判定并返回 domain.ValidationError（422 带 details）。
func (s *server) decideReview(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	rev := domain.RevisionID(r.PathValue("rev"))
	if rev == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	expected, err := parseIfMatch(r.Header.Get("If-Match"), etagRevision, string(rev))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body reviewDecisionBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(body.Reason)) > maxReviewReason {
		s.fail(w, r, invalid("reason", "LENGTH"))
		return
	}
	item, err := s.svc.DecideReview(r.Context(), *p, rev, expected, app.ReviewDecision{
		Approve:     body.Approve,
		Reason:      body.Reason,
		RatingTagID: body.RatingTagID,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if item == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// reviewPreview 处理 GET /admin/reviews/{rev}/preview：专用审核预览路由，
// 用例层额外检查受限标签与年龄分级（无权限 404）。
func (s *server) reviewPreview(w http.ResponseWriter, r *http.Request) {
	s.writePreview(w, r, "", domain.RevisionID(r.PathValue("rev")), true)
}

// reviewResource 处理 GET /admin/reviews/{rev}/resources/{rid}：审核路由下的贴图读取。
//
// 与审核预览同权限：管理员 + 该模型受限标签的组要求；不满足按不可见 404。
// 模型 ID 由用例层从 revision 反查，路径上不出现模型 ID，避免被用来枚举模型。
func (s *server) reviewResource(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	rev := domain.RevisionID(r.PathValue("rev"))
	artifactID := r.PathValue("rid")
	if rev == "" || artifactID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	res, err := s.svc.PreviewResource(r.Context(), *p, "", rev, artifactID, true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res == nil || !isAllowedAssetMediaType(res.MediaType) || res.Open == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	data, err := res.Open()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", res.MediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
