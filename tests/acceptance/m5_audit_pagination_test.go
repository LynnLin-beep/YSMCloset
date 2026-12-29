package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestAuditPagination 覆盖审计的续页游标。
//
// 事故形状：`GET /admin/audit` 一直接受 `cursor` 却不回传它，界面只能看第一页。
// 审计是**最新在前**，于是超过一页之后更早的 `policy.set` / `source.rename` 永远翻不到
// ——事后追责断链，而这正是审计表存在的意义。
func TestAuditPagination(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	// 造出可数的审计事件：创建 3 个标签（每个一条 audit）。
	for _, name := range []string{"标签甲", "标签乙", "标签丙"} {
		admin.Do(http.MethodPost, "/api/v1/admin/tags", map[string]any{
			"type": "custom", "name": name,
		}).mustStatus(t, http.StatusCreated, "create tag")
	}

	first := admin.Do(http.MethodGet, "/api/v1/admin/audit?limit=2", nil)
	first.mustStatus(t, http.StatusOK, "第一页")
	var page1 []domain.AuditEvent
	first.Decode(t, &page1)
	if len(page1) != 2 {
		t.Fatalf("第一页 %d 条，want 2", len(page1))
	}
	cursor := first.Header.Get("X-Next-Cursor")
	if cursor == "" {
		t.Fatal("满页响应缺少 X-Next-Cursor：更早的审计事件永远翻不到")
	}

	second := admin.Do(http.MethodGet, "/api/v1/admin/audit?limit=2&cursor="+cursor, nil)
	second.mustStatus(t, http.StatusOK, "第二页")
	var page2 []domain.AuditEvent
	second.Decode(t, &page2)
	if len(page2) == 0 {
		t.Fatal("第二页为空：游标没有真的续到更早的行")
	}

	// 两页不能有重复（游标是 (at, id) 的严格续页）。
	seen := map[domain.AuditEventID]bool{}
	for _, event := range append(page1, page2...) {
		if seen[event.ID] {
			t.Fatalf("审计事件在分页中重复：%s", event.ID)
		}
		seen[event.ID] = true
	}

	// 不存在的游标必须是 404（仓储层语义），而不是静默返回第一页——后者会让客户端
	// 拿着坏游标无限循环。
	admin.Do(http.MethodGet, "/api/v1/admin/audit?cursor=aud_nope", nil).
		mustStatus(t, http.StatusNotFound, "伪造审计游标")
}
