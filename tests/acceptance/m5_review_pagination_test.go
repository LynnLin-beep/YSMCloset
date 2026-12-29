package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestReviewQueuePagination 覆盖审核队列的续页游标。
//
// 事故形状：`GET /admin/reviews` 一直接受 `cursor`，却**从不回传**续页游标。于是任何
// 客户端都只能拿到第一页，而队列按 `updated_at DESC` 排序（最新优先）——
// 积压超过一页时，**最早的待审条目永远不出现**，管理员会以为"没人提交过"。
//
// 这里用三个待审模型 + limit=2 走两页，断言：第一页满页时带 `X-Next-Cursor`、
// 第二页拿到剩下那条、两页之间无重复无遗漏、末页不再带游标。
func TestReviewQueuePagination(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	// 三个不同的目录包 ⇒ 三个模型、三条待审条目。
	root := t.TempDir()
	for _, name := range []string{"模型甲", "模型乙", "模型丙"} {
		writePlainModelDir(t, root+"/"+name)
	}
	createRootAndScan(t, e, admin, root)
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 3
	}) {
		t.Fatal("ingest 未产出三条待审条目")
	}

	first := admin.Do(http.MethodGet, "/api/v1/admin/reviews?limit=2", nil)
	first.mustStatus(t, http.StatusOK, "第一页")
	var page1 []domain.ReviewItem
	first.Decode(t, &page1)
	if len(page1) != 2 {
		t.Fatalf("第一页 %d 条，want 2", len(page1))
	}
	cursor := first.Header.Get("X-Next-Cursor")
	if cursor == "" {
		t.Fatal("满页响应缺少 X-Next-Cursor：客户端无法取更早的待审条目")
	}

	second := admin.Do(http.MethodGet, "/api/v1/admin/reviews?limit=2&cursor="+cursor, nil)
	second.mustStatus(t, http.StatusOK, "第二页")
	var page2 []domain.ReviewItem
	second.Decode(t, &page2)
	if len(page2) != 1 {
		t.Fatalf("第二页 %d 条，want 1（三减二）", len(page2))
	}
	if next := second.Header.Get("X-Next-Cursor"); next != "" {
		t.Fatalf("末页不该再带游标，实际 %q", next)
	}

	// 两页合起来必须覆盖三条、且不重复（游标是 (updated_at, id) 的严格续页）。
	seen := map[domain.RevisionID]bool{}
	for _, item := range append(page1, page2...) {
		if seen[item.RevisionID] {
			t.Fatalf("条目在分页中重复出现：%s", item.RevisionID)
		}
		seen[item.RevisionID] = true
	}
	if len(seen) != 3 {
		t.Fatalf("两页合计 %d 条，want 3（有遗漏）", len(seen))
	}

	// 乱写游标必须被拒（不是静默返回第一页，否则客户端会无限循环）。
	admin.Do(http.MethodGet, "/api/v1/admin/reviews?cursor=not-a-real-cursor", nil).
		mustStatus(t, http.StatusConflict, "伪造游标")

	// 用 approval 消化掉一条，确认分页不影响正常审核路径（回归保护）。
	admin.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(page1[0].RevisionID), map[string]any{
		"approve":     true,
		"ratingTagId": string(rating),
	}, map[string]string{"If-Match": reviewETag(page1[0].RevisionID, page1[0].Version)}).
		mustStatus(t, http.StatusOK, "批准第一条")
}
