package acceptance

import (
	"net/http"
	"sort"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestGroupMembersReadBack 覆盖 GET /admin/groups/{id}/members。
//
// 为什么这条接口值得验收：`PUT .../members` 是**整体替换**，而组是受限标签的唯一授权依据。
// 没有读接口时，管理界面只能给一个"逗号分隔的用户 ID"输入框——看不见现有成员，也看不出
// 自己正在清空谁；清空输入框点保存就等于把该组的读取权限一次性撤光。这条用例钉住
// "写进去的成员能读回来"，以及"非管理员读不到"。
func TestGroupMembersReadBack(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	e.seedUser("editor", "editor-password-123", domain.RoleEditor)
	admin := e.login("admin", "admin-password-123")
	editor := e.login("editor", "editor-password-123")

	alice := e.seedUser("alice", "alice-password-123", domain.RoleViewer)
	bob := e.seedUser("bob", "bob-password-123", domain.RoleViewer)
	group := e.seedGroup("readers")

	path := "/api/v1/admin/groups/" + string(group) + "/members"

	// 先写：整体替换成 {alice, bob}。
	admin.Do(http.MethodPut, path, map[string]any{
		"userIds": []domain.UserID{alice, bob},
	}).mustStatus(t, http.StatusNoContent, "set group members")

	// 再读：必须能原样读回来（排序无关）。
	var body struct {
		UserIDs []domain.UserID `json:"userIds"`
	}
	admin.GetJSON(path, &body).mustStatus(t, http.StatusOK, "get group members")
	got := append([]domain.UserID(nil), body.UserIDs...)
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	want := []domain.UserID{alice, bob}
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("成员读回不一致：got %v want %v", got, want)
	}

	// 非管理员读不到（不是 403 之外的任何别的东西，也不能是空数组冒充成功）。
	editor.GetJSON(path, &body).mustStatus(t, http.StatusForbidden, "editor must not read members")

	// 不存在的组：404（不暴露"这个 ID 是否存在过"以外的信息）。
	admin.GetJSON("/api/v1/admin/groups/grp_nope/members", &body).
		mustStatus(t, http.StatusNotFound, "unknown group")

	// 清空成员后再读：必须是空数组而不是 200 + null（契约 required: [userIds]）。
	admin.Do(http.MethodPut, path, map[string]any{"userIds": []domain.UserID{}}).
		mustStatus(t, http.StatusNoContent, "clear group members")
	admin.GetJSON(path, &body).mustStatus(t, http.StatusOK, "get empty members")
	if body.UserIDs == nil {
		t.Fatal("空成员必须是 []，不能是 null（契约 required: [userIds]）")
	}
	if len(body.UserIDs) != 0 {
		t.Fatalf("清空后仍有成员：%v", body.UserIDs)
	}
}
