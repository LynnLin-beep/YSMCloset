package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

func adminHandler(t *testing.T, svc *fakeService) http.Handler {
	t.Helper()
	if svc.principalFn == nil {
		svc.principalFn = allowPrincipal(testAdmin())
	}
	return httpapi.New(svc, httpapi.Config{})
}

func TestAdminRootsAndScan(t *testing.T) {
	svc := &fakeService{}
	created := &domain.Root{ID: "root1", Path: "/srv/models", Label: "主库", Enabled: true, CreatedAt: time.Unix(1700000000, 0).UTC()}
	svc.rootsFn = func(context.Context, domain.Principal) ([]domain.Root, error) {
		return []domain.Root{*created}, nil
	}
	var gotPath, gotLabel string
	svc.createRootFn = func(_ context.Context, _ domain.Principal, path, label string, trusted bool) (*domain.Root, error) {
		gotPath, gotLabel = path, label
		return created, nil
	}
	var gotRoot domain.RootID
	svc.requestScanFn = func(_ context.Context, _ domain.Principal, rootID domain.RootID) (*app.ScanAccepted, error) {
		gotRoot = rootID
		return &app.ScanAccepted{JobID: "j-1"}, nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodGet, "/api/v1/admin/roots", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var roots []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &roots); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(roots) != 1 || roots[0]["id"] != "root1" {
		t.Fatalf("roots = %v", roots)
	}

	rec = serve(h, http.MethodPost, "/api/v1/admin/roots", `{"path":"/srv/models","label":"主库"}`, authed()...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPath != "/srv/models" || gotLabel != "主库" {
		t.Errorf("path=%q label=%q", gotPath, gotLabel)
	}

	rec = serve(h, http.MethodPost, "/api/v1/admin/roots/root1/scans", "", authed()...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var accepted struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if accepted.JobID != "j-1" || gotRoot != "root1" {
		t.Errorf("accepted=%+v root=%q", accepted, gotRoot)
	}

	if rec := serve(h, http.MethodPost, "/api/v1/admin/roots", `{}`, authed()...); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺 path status = %d, want 422", rec.Code)
	}
}

func TestAdminJobStatus(t *testing.T) {
	svc := &fakeService{}
	now := time.Unix(1700000000, 0).UTC()
	svc.jobFn = func(_ context.Context, _ domain.Principal, id domain.JobID) (*domain.JobView, error) {
		if id != "j1" {
			t.Errorf("id = %q", id)
		}
		return &domain.JobView{ID: "j1", Kind: domain.JobScanRoot, State: domain.JobRunning, Attempts: 1,
			CreatedAt: now, UpdatedAt: now}, nil
	}
	h := adminHandler(t, svc)
	rec := serve(h, http.MethodGet, "/api/v1/admin/jobs/j1", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var job struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		State    string `json:"state"`
		Attempts int    `json:"attempts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if job.ID != "j1" || job.Kind != "scan_root" || job.State != "running" || job.Attempts != 1 {
		t.Fatalf("unexpected job: %+v", job)
	}
}

func TestAdminReviewsListAndDecide(t *testing.T) {
	svc := &fakeService{}
	now := time.Unix(1700000000, 0).UTC()
	svc.reviewsFn = func(_ context.Context, _ domain.Principal, after string, limit int) ([]domain.ReviewItem, string, error) {
		if after != "cur" || limit != 5 {
			t.Errorf("after=%q limit=%d", after, limit)
		}
		return []domain.ReviewItem{{
			RevisionID: "rev1", ModelID: "m1", DisplayName: "小狐", State: domain.ModelPendingReview,
			Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK}, Redacted: true, SubmittedAt: now,
		}}, "next-cursor", nil
	}
	var gotExpected int64
	var gotDecision app.ReviewDecision
	svc.decideFn = func(_ context.Context, _ domain.Principal, rev domain.RevisionID, expected int64, dec app.ReviewDecision) (*domain.ReviewItem, error) {
		if rev != "rev1" {
			t.Errorf("rev = %q", rev)
		}
		gotExpected, gotDecision = expected, dec
		return &domain.ReviewItem{RevisionID: "rev1", ModelID: "m1", State: domain.ModelPublished,
			Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK}, SubmittedAt: now}, nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodGet, "/api/v1/admin/reviews?cursor=cur&limit=5", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	// 续页游标必须真的下发：只接受不回传时，客户端永远只能拿第一页，
	// 而队列是最新优先 —— 积压超过一页后最早的待审条目会从界面上消失。
	if got := rec.Header().Get("X-Next-Cursor"); got != "next-cursor" {
		t.Fatalf("X-Next-Cursor = %q, want next-cursor（否则客户端无法翻页）", got)
	}
	var items []struct {
		RevisionID string `json:"revisionId"`
		ModelID    string `json:"modelId"`
		Redacted   bool   `json:"redacted"`
		Capability struct {
			Indexed string `json:"indexed"`
			Static  string `json:"static"`
			Wheel   string `json:"wheel"`
		} `json:"capability"`
		SubmittedAt string `json:"submittedAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(items) != 1 || !items[0].Redacted || items[0].RevisionID != "rev1" || items[0].SubmittedAt == "" {
		t.Fatalf("unexpected items: %+v", items)
	}

	opts := append(authed(), header("If-Match", `"r-rev1-3"`))
	rec = serve(h, http.MethodPatch, "/api/v1/admin/reviews/rev1",
		`{"approve":true,"ratingTagId":"t-general"}`, opts...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotExpected != 3 {
		t.Errorf("expectedVersion = %d, want 3", gotExpected)
	}
	if !gotDecision.Approve || gotDecision.RatingTagID == nil || *gotDecision.RatingTagID != "t-general" {
		t.Errorf("decision = %+v", gotDecision)
	}

	// 缺 If-Match → 412
	rec = serve(h, http.MethodPatch, "/api/v1/admin/reviews/rev1", `{"approve":false}`, authed()...)
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("缺 If-Match status = %d, want 412", rec.Code)
	}
}

func TestAdminReviewPreviewUsesAdminRoute(t *testing.T) {
	svc := &fakeService{}
	svc.previewFn = func(_ context.Context, _ domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*app.PreviewBundle, error) {
		if !adminRoute || rev != "rev1" {
			t.Errorf("adminRoute=%v rev=%q", adminRoute, rev)
		}
		return &app.PreviewBundle{IR: []byte(`{"schema":"ysmcloset.preview/1"}`)}, nil
	}
	h := adminHandler(t, svc)
	rec := serve(h, http.MethodGet, "/api/v1/admin/reviews/rev1/preview", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.ysmcloset.preview-ir+json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestAdminUsers(t *testing.T) {
	svc := &fakeService{}
	now := time.Unix(1700000000, 0).UTC()
	user := domain.User{ID: "u1", Username: "amy", Role: domain.RoleEditor, Active: true, RowVersion: 2,
		CreatedAt: now, UpdatedAt: now}
	svc.usersFn = func(_ context.Context, _ domain.Principal, after string, limit int) ([]domain.User, string, error) {
		if after != "" || limit != 50 {
			t.Errorf("after=%q limit=%d（默认应 50）", after, limit)
		}
		return []domain.User{user}, "u1", nil
	}
	var created app.CreateUserRequest
	svc.createUserFn = func(_ context.Context, _ domain.Principal, req app.CreateUserRequest) (*domain.User, error) {
		created = req
		return &user, nil
	}
	var updated app.UpdateUserRequest
	svc.updateUserFn = func(_ context.Context, _ domain.Principal, id domain.UserID, req app.UpdateUserRequest) (*domain.User, error) {
		if id != "u1" {
			t.Errorf("id = %q", id)
		}
		updated = req
		return &user, nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodGet, "/api/v1/admin/users", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	// 续页游标必须真的下发：没有它，界面只能显示第一页且没有任何"还有更多"的提示，
	// 账户较多的部署里后创建的管理员在界面上根本不存在。
	if got := rec.Header().Get("X-Next-Cursor"); got != "u1" {
		t.Fatalf("X-Next-Cursor = %q, want u1", got)
	}
	var users []struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		Role       string `json:"role"`
		Active     bool   `json:"active"`
		RowVersion int64  `json:"rowVersion"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &users); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(users) != 1 || users[0].RowVersion != 2 || users[0].Role != "editor" {
		t.Fatalf("unexpected users: %+v", users)
	}

	rec = serve(h, http.MethodPost, "/api/v1/admin/users",
		`{"username":"amy","password":"0123456789ab","role":"editor","groups":["g1"]}`, authed()...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if created.Username != "amy" || created.Role != domain.RoleEditor || len(created.Groups) != 1 {
		t.Errorf("created = %+v", created)
	}

	// 密码长度 12：11 个字符应 422。
	if rec := serve(h, http.MethodPost, "/api/v1/admin/users",
		`{"username":"bob","password":"01234567890","role":"viewer"}`, authed()...); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("短密码 status = %d, want 422", rec.Code)
	}
	// 非法角色 422。
	if rec := serve(h, http.MethodPost, "/api/v1/admin/users",
		`{"username":"bob","password":"0123456789ab","role":"god"}`, authed()...); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("非法角色 status = %d, want 422", rec.Code)
	}

	rec = serve(h, http.MethodPatch, "/api/v1/admin/users/u1",
		`{"expectedRowVersion":2,"active":false}`, authed()...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if updated.ExpectedRowVersion != 2 || updated.Active == nil || *updated.Active {
		t.Errorf("updated = %+v", updated)
	}
}

func TestAdminGroupsAndMembers(t *testing.T) {
	svc := &fakeService{}
	svc.groupsFn = func(context.Context, domain.Principal) ([]domain.Group, error) {
		return []domain.Group{{ID: "g1", Name: "family"}}, nil
	}
	svc.createGroupFn = func(_ context.Context, _ domain.Principal, name string) (*domain.Group, error) {
		return &domain.Group{ID: "g2", Name: name}, nil
	}
	var gotMembers []domain.UserID
	svc.setMembersFn = func(_ context.Context, _ domain.Principal, id domain.GroupID, ids []domain.UserID) error {
		if id != "g1" {
			t.Errorf("id = %q", id)
		}
		gotMembers = ids
		return nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodGet, "/api/v1/admin/groups", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = serve(h, http.MethodPost, "/api/v1/admin/groups", `{"name":"family"}`, authed()...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec = serve(h, http.MethodPut, "/api/v1/admin/groups/g1/members", `{"userIds":["u1","u2"]}`, authed()...)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("members status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if len(gotMembers) != 2 || gotMembers[0] != "u1" {
		t.Errorf("members = %v", gotMembers)
	}
	if rec := serve(h, http.MethodPut, "/api/v1/admin/groups/g1/members", `{}`, authed()...); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺 userIds status = %d, want 422", rec.Code)
	}
}

func TestAdminTagsPoliciesAudit(t *testing.T) {
	svc := &fakeService{}
	typ := domain.TagAuthor
	svc.tagsFn = func(_ context.Context, _ domain.Principal, gotType *domain.TagType, after string, limit int) ([]domain.Tag, error) {
		if gotType == nil || *gotType != typ {
			t.Errorf("type = %v", gotType)
		}
		if limit != 100 {
			t.Errorf("默认 limit = %d, want 100", limit)
		}
		return []domain.Tag{{ID: "t1", Type: domain.TagAuthor, Name: "小狐", Canonical: "小狐"}}, nil
	}
	var createdType domain.TagType
	svc.createTagFn = func(_ context.Context, _ domain.Principal, t2 domain.TagType, name string) (*domain.Tag, error) {
		createdType = t2
		return &domain.Tag{ID: "t2", Type: t2, Name: name, Canonical: name}, nil
	}
	svc.policiesFn = func(context.Context, domain.Principal) ([]domain.TagPolicy, error) {
		return []domain.TagPolicy{{TagID: "t9", GroupIDs: []domain.GroupID{"g1"}}}, nil
	}
	svc.impactFn = func(_ context.Context, _ domain.Principal, tagID domain.TagID) (*app.PolicyImpact, error) {
		return &app.PolicyImpact{TagID: tagID, AffectedCount: 4, VisibleToCaller: 2}, nil
	}
	var gotPolicyGroups []domain.GroupID
	var gotPolicyVersion *int64
	svc.setPolicyFn = func(_ context.Context, _ domain.Principal, tagID domain.TagID, groups []domain.GroupID, expected *int64) error {
		gotPolicyGroups, gotPolicyVersion = groups, expected
		return nil
	}
	var gotAudit domain.AuditFilter
	svc.auditFn = func(_ context.Context, _ domain.Principal, f domain.AuditFilter) ([]domain.AuditEvent, string, error) {
		gotAudit = f
		return []domain.AuditEvent{{ID: "a1", Action: "policy.set", ObjectType: "tag", ObjectID: "t9",
			At: time.Unix(1700000000, 0).UTC()}}, "aud-next", nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodGet, "/api/v1/admin/tags?type=author", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("tags status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec = serve(h, http.MethodPost, "/api/v1/admin/tags", `{"type":"work","name":"作品"}`, authed()...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tag status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if createdType != domain.TagWork {
		t.Errorf("created type = %q", createdType)
	}
	if rec := serve(h, http.MethodGet, "/api/v1/admin/tags?type=bogus", "", sessionCookie("s")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("非法 type status = %d, want 422", rec.Code)
	}

	if rec := serve(h, http.MethodGet, "/api/v1/admin/tag-policies", "", sessionCookie("s")); rec.Code != http.StatusOK {
		t.Fatalf("policies status = %d", rec.Code)
	}
	rec = serve(h, http.MethodGet, "/api/v1/admin/tag-policies/t9", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("impact status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var impact struct {
		TagID           string `json:"tagId"`
		AffectedCount   int    `json:"affectedCount"`
		VisibleToCaller int    `json:"visibleToCaller"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &impact); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if impact.TagID != "t9" || impact.AffectedCount != 4 || impact.VisibleToCaller != 2 {
		t.Fatalf("impact = %+v", impact)
	}

	opts := append(authed(), header("If-Match", `"p-t9-6"`))
	rec = serve(h, http.MethodPut, "/api/v1/admin/tag-policies/t9", `{"groupIds":["g1","g2"]}`, opts...)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("set policy status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPolicyVersion == nil || *gotPolicyVersion != 6 || len(gotPolicyGroups) != 2 {
		t.Errorf("groups=%v version=%v", gotPolicyGroups, gotPolicyVersion)
	}

	rec = serve(h, http.MethodGet, "/api/v1/admin/audit?action=policy.set&objectType=tag&objectId=t9&limit=10", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("audit status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotAudit.Action != "policy.set" || gotAudit.ObjectType != "tag" || gotAudit.ObjectID != "t9" || gotAudit.Limit != 10 {
		t.Errorf("audit filter = %+v", gotAudit)
	}
}

// TestPatchRootDownloadEnabled 断言根级下载开关（全局开关之外的第二道收紧）能被管理端写入。
//
// 默认 true（列默认 1 = 不额外限制），因此"关掉"必须是显式动作并写审计；
// 三个字段各自可选、可同时给（各写一条审计），至少要给一个。
func TestPatchRootDownloadEnabled(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.setRootDownloadFn = func(_ context.Context, _ domain.Principal, rootID domain.RootID, enabled bool) error {
		if rootID != "root1" {
			t.Errorf("rootID = %q", rootID)
		}
		if enabled {
			t.Error("收到 true，期望 false")
		}
		return nil
	}
	svc.setRootFilenameTagsFn = func(context.Context, domain.Principal, domain.RootID, bool) error {
		t.Error("未提供 filenameTags 时不应触发它")
		return nil
	}

	rec := serve(h, http.MethodPatch, "/api/v1/admin/roots/root1", `{"downloadEnabled":false}`, authed()...)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if !svc.called("SetRootDownloadEnabled") {
		t.Error("未调用 SetRootDownloadEnabled")
	}

	// 三个都缺 → 422（没有可改的字段，多半是客户端写错了）
	rec = serve(h, http.MethodPatch, "/api/v1/admin/roots/root1", `{}`, authed()...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空 body status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestSetPolicyIfMatchMapping 断言 If-Match 的三种输入到用例层的映射。
//
// 这条是"handler 解析了、用例层没用"那类事故的最小防线：412 不出现时，前端与运维
// 都以为并发写被保护了。三种输入必须可区分：
//   - 没带 If-Match      ⇒ nil（无条件覆盖）
//   - 带了版本 0         ⇒ 指向 0（"我认为策略还不存在"，策略已存在时服务端会 412）
//   - 带了版本 N         ⇒ 指向 N
//
// 用例层拒绝（domain.ErrPreconditionFailed）必须映射成 412，而不是 400/500。
func TestSetPolicyIfMatchMapping(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	var got *int64
	svc.setPolicyFn = func(_ context.Context, _ domain.Principal, _ domain.TagID,
		_ []domain.GroupID, expected *int64) error {
		got = expected
		return nil
	}

	if rec := serve(h, http.MethodPut, "/api/v1/admin/tag-policies/t9",
		`{"groupIds":[]}`, authed()...); rec.Code != http.StatusNoContent {
		t.Fatalf("无 If-Match 的 PUT status=%d (body=%s)", rec.Code, rec.Body.String())
	}
	if got != nil {
		t.Fatalf("无 If-Match 必须传 nil，实际 %d（否则「没带条件」会被当成「期望版本 0」）", *got)
	}

	opts := append(authed(), header("If-Match", `"p-t9-0"`))
	if rec := serve(h, http.MethodPut, "/api/v1/admin/tag-policies/t9",
		`{"groupIds":[]}`, opts...); rec.Code != http.StatusNoContent {
		t.Fatalf("带 If-Match 的 PUT status=%d (body=%s)", rec.Code, rec.Body.String())
	}
	if got == nil || *got != 0 {
		t.Fatalf("If-Match 版本 0 必须传指向 0 的指针，实际 %v", got)
	}

	svc.setPolicyFn = func(_ context.Context, _ domain.Principal, _ domain.TagID,
		_ []domain.GroupID, _ *int64) error {
		return domain.ErrPreconditionFailed
	}
	if rec := serve(h, http.MethodPut, "/api/v1/admin/tag-policies/t9",
		`{"groupIds":[]}`, authed()...); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("用例层拒绝时 status=%d want 412", rec.Code)
	}
}
