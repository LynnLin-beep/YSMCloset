package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestUsersPagination 覆盖账户列表的续页游标。
//
// 事故形状与审核队列/审计同构：接口接受 `cursor` 却不回传续页游标，界面只能显示第一页、
// 而且没有任何"还有更多"的提示。账户较多的部署里，**后创建的管理员在界面上根本不存在**
// ——用户只会以为"没建成功"，然后在命令行里再建一个同名账户。
func TestUsersPagination(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	// 再建三个账户（加上 seedAdmin 的 1 个 = 4）。
	for _, name := range []string{"alice", "bob", "carol"} {
		e.seedUser(name, name+"-password-123", domain.RoleViewer)
	}

	// 注意 limit=3 而不是 2：游标的语义是"**满页**就可能还有下一页"（服务端不知道后面
	// 还有没有，多探一次是客户端的事）。用 3 能让第二页恰好只剩 1 个，从而同时验证
	// "满页带游标"与"非满页不带游标"两条。
	first := admin.Do(http.MethodGet, "/api/v1/admin/users?limit=3", nil)
	first.mustStatus(t, http.StatusOK, "第一页")
	var page1 []domain.User
	first.Decode(t, &page1)
	if len(page1) != 3 {
		t.Fatalf("第一页 %d 个账户，want 3", len(page1))
	}
	cursor := first.Header.Get("X-Next-Cursor")
	if cursor == "" {
		t.Fatal("满页响应缺少 X-Next-Cursor：后创建的管理员在界面上永远看不到")
	}

	second := admin.Do(http.MethodGet, "/api/v1/admin/users?limit=3&cursor="+cursor, nil)
	second.mustStatus(t, http.StatusOK, "第二页")
	var page2 []domain.User
	second.Decode(t, &page2)
	if len(page2) != 1 {
		t.Fatalf("第二页 %d 个账户，want 1（四减三）", len(page2))
	}
	if next := second.Header.Get("X-Next-Cursor"); next != "" {
		t.Fatalf("末页不该再带游标，实际 %q", next)
	}

	// 两页合起来覆盖 4 个账户、且不重复（游标是 id 升序的严格续页）。
	seen := map[domain.UserID]bool{}
	for _, u := range append(page1, page2...) {
		if seen[u.ID] {
			t.Fatalf("账户在分页中重复：%s", u.ID)
		}
		seen[u.ID] = true
	}
	if len(seen) != 4 {
		t.Fatalf("两页合计 %d 个账户，want 4（有遗漏）", len(seen))
	}

	// 不存在的游标：仓储返回 ErrNotFound → 404（不静默回第一页，否则客户端无限循环）。
	admin.Do(http.MethodGet, "/api/v1/admin/users?cursor=usr_nope", nil).
		mustStatus(t, http.StatusNotFound, "伪造账户游标")
}
