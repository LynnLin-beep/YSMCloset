package acceptance

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// reviewETag 按契约格式生成审核版本的强 ETag。
func reviewETag(id domain.RevisionID, version int64) string {
	return fmt.Sprintf(`"r-%s-%d"`, id, version)
}

// waitUntil 轮询条件直到成立或超时（30 秒）。
//
// 为什么是 30 s 而不是 10 s：这是**上限**不是期望值。`go test ./...` 会并行跑各个包，
// 而本包里的作业（扫描 → ingest → 解码）会和 internal/persistence/mariadb 的几百个用例
// 抢同一台 4 vCPU 机器与同一个 MariaDB 实例。实测在满载时一次合法作业能超过 10 s，
// 于是出现"单跑 0.7 s 通过、全量跑 19 s 超时"的假红——这类 flake 会让人开始忽略 CI。
func waitUntil(cond func() bool) bool {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// TestIngestReviewPublishFlow 覆盖 M1 主链路：
// 配置根目录 → 扫描 → ingest → 待审 → 批准并绑定年龄分级 → 发布 → 可见可检索。
func TestIngestReviewPublishFlow(t *testing.T) {
	e := newEnv(t)
	e.seedUser("admin", "admin-password-123", domain.RoleAdmin)
	e.seedUser("viewer", "viewer-password-123", domain.RoleViewer)
	admin := e.login("admin", "admin-password-123")
	viewer := e.login("viewer", "viewer-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	// 1) 配置根目录
	root := fixtureDir(t, "plain-dir")
	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]string{
		"path": root, "label": "synthetic",
	}).mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)
	if created.ID == "" {
		t.Fatal("root id is empty")
	}

	// 2) 触发扫描并等待作业完成
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "request scan").Decode(t, &accepted)
	if accepted.JobID == "" {
		t.Fatal("scan job id is empty")
	}
	if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("scan job state=%s want succeeded", state)
	}

	// 3) ingest 作业跑完后应出现恰好一条待审条目
	var reviews []domain.ReviewItem
	ok := waitUntil(func() bool {
		var page []domain.ReviewItem
		if r := admin.GetJSON("/api/v1/admin/reviews", &page); r.Status != http.StatusOK {
			return false
		}
		reviews = page
		return len(page) == 1
	})
	if !ok || len(reviews) != 1 {
		t.Fatalf("expected exactly 1 pending review, got %d", len(reviews))
	}
	item := reviews[0]
	if item.Redacted {
		t.Fatal("admin must see unredacted review metadata")
	}
	if item.Version == 0 {
		t.Fatal("review item must expose version for If-Match")
	}
	if item.Capability.Indexed != domain.CapabilityOK {
		t.Fatalf("indexed capability=%q want ok", item.Capability.Indexed)
	}

	// 4) 待审期间普通用户不可见（发布前不可读）
	var viewerPage struct {
		Items []domain.ModelSummary `json:"items"`
	}
	viewer.GetJSON("/api/v1/models", &viewerPage).mustStatus(t, http.StatusOK, "viewer search")
	if len(viewerPage.Items) != 0 {
		t.Fatalf("pending model leaked to viewer: %d items", len(viewerPage.Items))
	}

	// 5) 批准（带 If-Match 与年龄分级）
	admin.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(item.RevisionID), map[string]any{
		"approve":     true,
		"ratingTagId": string(rating),
	}, map[string]string{"If-Match": reviewETag(item.RevisionID, item.Version)}).
		mustStatus(t, http.StatusOK, "approve review")

	// 6) 发布后对浏览者可见，并能搜索到
	var page struct {
		Items  []domain.ModelSummary `json:"items"`
		Facets struct {
			Rating []domain.FacetCount `json:"rating"`
		} `json:"facets"`
	}
	viewer.GetJSON("/api/v1/models", &page).mustStatus(t, http.StatusOK, "viewer search after publish")
	if len(page.Items) != 1 {
		t.Fatalf("published model not visible to viewer: %d items", len(page.Items))
	}
	if page.Items[0].State != domain.ModelPublished {
		t.Fatalf("model state=%q want published", page.Items[0].State)
	}
	if len(page.Facets.Rating) != 1 || page.Facets.Rating[0].TagID != rating {
		t.Fatalf("rating facet missing: %+v", page.Facets.Rating)
	}

	// 7) 详情可读；未发布预览返回 404（index-only 口径）
	modelID := page.Items[0].ID
	viewer.GetJSON("/api/v1/models/"+string(modelID), nil).mustStatus(t, http.StatusOK, "viewer detail")
	viewer.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/revisions/"+string(item.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusNotFound, "preview unavailable in index-only mode")

	// 7.5) 用同一个 ETag 重复审核必须 412：审核已改变聚合版本，旧前置条件失效
	admin.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(item.RevisionID), map[string]any{
		"approve": true, "ratingTagId": string(rating),
	}, map[string]string{"If-Match": reviewETag(item.RevisionID, item.Version)}).
		mustStatus(t, http.StatusPreconditionFailed, "repeated approve with stale ETag")

	// 8) 无 If-Match 的审核请求必须 412（不允许静默覆盖）
	admin.Do(http.MethodPatch, "/api/v1/admin/reviews/"+string(item.RevisionID), map[string]any{
		"approve": true, "ratingTagId": string(rating),
	}).mustStatus(t, http.StatusPreconditionFailed, "review without If-Match")
}

// TestReviewRejectsMissingRating 覆盖「批准必须给年龄分级」的 422。
func TestReviewRejectsMissingRating(t *testing.T) {
	e := newEnv(t)
	e.seedUser("admin", "admin-password-123", domain.RoleAdmin)
	admin := e.login("admin", "admin-password-123")

	root := fixtureDir(t, "plain-dir")
	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]string{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "request scan").Decode(t, &accepted)
	e.waitForJob(admin, string(accepted.JobID))

	var reviews []domain.ReviewItem
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &page)
		reviews = page
		return len(page) == 1
	}) {
		t.Fatal("no pending review appeared")
	}
	item := reviews[0]
	admin.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(item.RevisionID), map[string]any{
		"approve": true,
	}, map[string]string{"If-Match": reviewETag(item.RevisionID, item.Version)}).
		mustStatus(t, http.StatusUnprocessableEntity, "approve without rating")
}
