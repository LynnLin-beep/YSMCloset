package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestAdminReviewPreviewRoutes 覆盖审核预览的两条管理路由。
//
// 事故形状：httpapi 的 reviewPreview / reviewResource 调用例层时传的是**空模型 ID**
// （路径 /admin/reviews/{rev}/preview 上刻意没有模型 ID，注释说"由用例层从 revision
// 反查"，但用例层并没有做反查），而 app.Preview 第一句就是 Models().Get(ctx, id) ⇒
// 一律 ErrNotFound ⇒ 两条路由**永远 404**，而契约（openapi）写着 200。
// 后果有两层：
//   - 评审流程看不见资产，只能盲批；
//   - previewAccess 里"管理权不带来读取权"那条规则在生产路径上从未被执行过，
//     等于该 ACL 规则没有运行时证据。
//
// 这里断言三件事：管理员能读到待审 IR（200）、非管理员打同一条路由是 404、
// 以及 revision 必须属于路径上的模型（拿 A 的可见 id + B 的 rev 读不到 B）。
func TestAdminReviewPreviewRoutes(t *testing.T) {
	e := newEnv(t)
	e.seedUser("admin", "admin-password-123", domain.RoleAdmin)
	e.seedUser("editor", "editor-password-123", domain.RoleEditor)
	admin := e.login("admin", "admin-password-123")
	editor := e.login("editor", "editor-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	// 两个可信根 ⇒ 两个模型、两条待审版本（binding 需要两个不同的 (model, rev) 组合）。
	for _, fixture := range []string{"roulette", "modern-roulette"} {
		var created domain.Root
		admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{
			"path": fixtureDir(t, fixture), "trusted": true,
		}).mustStatus(t, http.StatusCreated, "create root "+fixture).Decode(t, &created)
		var accepted struct {
			JobID domain.JobID `json:"jobId"`
		}
		admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
			mustStatus(t, http.StatusAccepted, "scan "+fixture).Decode(t, &accepted)
		if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
			t.Fatalf("scan job for %s state=%s", fixture, state)
		}
	}

	var items []domain.ReviewItem
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		if r := admin.GetJSON("/api/v1/admin/reviews", &page); r.Status != http.StatusOK {
			return false
		}
		items = page
		return len(page) >= 2
	}) {
		t.Fatalf("等待两条待审条目超时，实际 %d 条", len(items))
	}
	items = items[:2]
	if items[0].ModelID == items[1].ModelID {
		t.Fatalf("用例需要两个不同模型，实际都是 %s", items[0].ModelID)
	}
	first, second := items[0], items[1]

	// 1) 管理审核预览：200 + 真正的 IR（修复前这里是 404）。
	r := admin.Do(http.MethodGet, "/api/v1/admin/reviews/"+string(second.RevisionID)+"/preview", nil)
	r.mustStatus(t, http.StatusOK, "admin review preview")
	var ir map[string]any
	if err := json.Unmarshal(r.Body, &ir); err != nil {
		t.Fatalf("decode IR: %v (%s)", err, truncate(r.Body))
	}
	if len(ir) == 0 {
		t.Fatal("审核预览返回的 IR 是空的")
	}

	// 审核通道还要能取到**贴图**：审核要判的正是贴图缺失/串色/UV 错，只给几何等于让审核盲批。
	// 资源路由 (/admin/reviews/{rev}/resources/{rid}) 与预览路由同权限，路径上没有模型 ID。
	refs, _ := ir["resources"].([]any)
	if len(refs) == 0 {
		t.Fatalf("IR 里没有 resources，无法验证贴图通道：%v", ir)
	}
	ref, _ := refs[0].(map[string]any)
	rid, _ := ref["id"].(string)
	if rid == "" {
		t.Fatalf("IR resources[0] 缺 id：%v", ref)
	}
	res := admin.Do(http.MethodGet, "/api/v1/admin/reviews/"+string(second.RevisionID)+"/resources/"+rid, nil)
	res.mustStatus(t, http.StatusOK, "review resource")
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/") {
		t.Fatalf("审核资源 Content-Type=%q，期望 image/*", ct)
	}
	if len(res.Body) == 0 {
		t.Fatal("审核资源响应体为空")
	}

	// 2) 管理权不带来读取权：非管理员打同一条路由必须 404（不是 403：不暴露存在性）。
	editor.Do(http.MethodGet, "/api/v1/admin/reviews/"+string(second.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusNotFound, "editor must not read review preview")

	// 3) 绑定校验：把 first 的模型批准发布，然后用 first 的模型 ID 去读 second 的版本。
	admin.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(first.RevisionID), map[string]any{
		"approve":     true,
		"ratingTagId": string(rating),
	}, map[string]string{"If-Match": reviewETag(first.RevisionID, first.Version)}).
		mustStatus(t, http.StatusOK, "approve first review")

	// 自己的版本读得到（证明这条路径本身是通的，404 不是因为别的原因）。
	admin.Do(http.MethodGet, "/api/v1/models/"+string(first.ModelID)+
		"/revisions/"+string(first.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusOK, "own revision preview")
	// 别人的版本读不到：revision 必须属于路径上的模型。
	admin.Do(http.MethodGet, "/api/v1/models/"+string(first.ModelID)+
		"/revisions/"+string(second.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusNotFound, "foreign revision must not be readable via own model id")
}
