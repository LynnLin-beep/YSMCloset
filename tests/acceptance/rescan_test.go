package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestRescanIsIdempotent 覆盖「重扫不重复入库」（M1 验收项）。
func TestRescanIsIdempotent(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := fixtureDir(t, "plain-dir")
	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]string{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)

	scan := func(why string) {
		var accepted struct {
			JobID domain.JobID `json:"jobId"`
		}
		admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
			mustStatus(t, http.StatusAccepted, why).Decode(t, &accepted)
		if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
			t.Fatalf("%s: job state=%s", why, state)
		}
	}

	scan("first scan")
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &page)
		return len(page) == 1
	}) {
		t.Fatal("first scan produced no pending review")
	}

	// 再扫两次：内容未变，不得新增模型/版本/待审条目。
	scan("second scan")
	scan("third scan")

	var reviews []domain.ReviewItem
	admin.GetJSON("/api/v1/admin/reviews", &reviews).mustStatus(t, http.StatusOK, "reviews")
	if len(reviews) != 1 {
		t.Fatalf("rescan duplicated review items: %d", len(reviews))
	}

	var models struct {
		Items []domain.ModelSummary `json:"items"`
	}
	admin.GetJSON("/api/v1/models", &models)
	// 模型处于待审，普通搜索看不到；直接用 doctor 视角查库计数。
	if n := countRows(t, e, "SELECT COUNT(*) FROM models"); n != 1 {
		t.Fatalf("models=%d want 1 after rescans", n)
	}
	if n := countRows(t, e, "SELECT COUNT(*) FROM model_revisions"); n != 1 {
		t.Fatalf("revisions=%d want 1 after rescans", n)
	}
	if n := countRows(t, e, "SELECT COUNT(*) FROM sources"); n != 1 {
		t.Fatalf("sources=%d want 1 after rescans", n)
	}
}

// TestCursorBinding 覆盖游标的三种失效条件（M1 验收项）。
func TestCursorBinding(t *testing.T) {
	e := newEnv(t)
	e.seedUser("alice", "alice-password-123", domain.RoleViewer)
	e.seedUser("bob", "bob-password-123", domain.RoleViewer)
	// 造 3 个可见模型；limit=1 保证第一页有 nextCursor。
	for _, name := range []string{"alpha", "beta", "gamma"} {
		e.seedModel(name)
	}
	alice := e.login("alice", "alice-password-123")
	bob := e.login("bob", "bob-password-123")

	var first struct {
		Items      []domain.ModelSummary `json:"items"`
		NextCursor string                `json:"nextCursor"`
	}
	alice.GetJSON("/api/v1/models?limit=1", &first).mustStatus(t, http.StatusOK, "page 1")
	if first.NextCursor == "" {
		t.Fatal("expected a nextCursor with limit=1 and 3 models")
	}

	// 1) 同用户续页应成功
	var second struct {
		Items []domain.ModelSummary `json:"items"`
	}
	alice.GetJSON("/api/v1/models?limit=1&cursor="+first.NextCursor, &second).
		mustStatus(t, http.StatusOK, "same-user page 2")
	if len(second.Items) != 1 {
		t.Fatalf("page 2 items=%d want 1", len(second.Items))
	}

	// 2) 跨用户必须 409
	var errBody struct {
		Code string `json:"code"`
	}
	r := bob.GetJSON("/api/v1/models?limit=1&cursor="+first.NextCursor, &errBody)
	r.mustStatus(t, http.StatusConflict, "cross-user cursor")
	if errBody.Code != "CURSOR_STALE" {
		t.Fatalf("code=%q want CURSOR_STALE", errBody.Code)
	}

	// 3) 策略代次变化后旧游标必须 409（撤权也要让续页失效）
	e.setPolicy(e.seedTag("sensitive", domain.TagCustom)) // 新建策略 → 递增 policy_epoch
	var stale struct {
		Code string `json:"code"`
	}
	alice.GetJSON("/api/v1/models?limit=1&cursor="+first.NextCursor, &stale).
		mustStatus(t, http.StatusConflict, "cursor after policy change")
	if stale.Code != "CURSOR_STALE" {
		t.Fatalf("code=%q want CURSOR_STALE", stale.Code)
	}

	// 4) 篡改过的游标同样 409（解码失败不当 500）
	alice.GetJSON("/api/v1/models?limit=1&cursor=not-a-cursor", nil).
		mustStatus(t, http.StatusConflict, "garbage cursor")
}
