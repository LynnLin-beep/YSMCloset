package httpapi

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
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
	items, err := s.svc.Reviews(r.Context(), *p, q.Get("cursor"), limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// reviewDecisionBody 是 PATCH /admin/reviews/{rev} 的请求体。
type reviewDecisionBody struct {
	Approve     bool            `json:"approve"`
	Reason      string          `json:"reason,omitempty"`
	RatingTagID *domain.TagID   `json:"ratingTagId,omitempty"`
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
