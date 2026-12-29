package acceptance

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestTagPolicyIfMatchPreventsLostUpdate 覆盖 §4.2 的「If-Match 阻止并发覆盖」。
//
// 事故形状：handler 解析 If-Match、用例层签名也收了 expectedVersion，但函数体里
// **从未使用**它（Policies().Set 也没有版本入参），于是 412 永远不会出现：
// 两个管理员各自打开策略页、B 后保存，A 的撤销就被静默回滚——而这改的是**授权范围**。
//
// 这里用真实 HTTP + 真实库走一遍，断言三件事：
//  1. GET 下发的 version 就是 If-Match 要回传的值；
//  2. 带**正确**版本可以写，写完版本必须变（否则 CAS 形同虚设）；
//  3. 带**陈旧**版本被 412 拒绝，且策略内容一个字都没变。
func TestTagPolicyIfMatchPreventsLostUpdate(t *testing.T) {
	e := newEnv(t)
	e.seedUser("admin", "admin-password-123", domain.RoleAdmin)
	admin := e.login("admin", "admin-password-123")
	tag := e.seedTag("r18", domain.TagRating)
	groupA := e.seedGroup("group-a")
	groupB := e.seedGroup("group-b")

	type policyView struct {
		TagID    string   `json:"tagId"`
		GroupIDs []string `json:"groupIds"`
		Version  int64    `json:"version"`
	}
	readPolicy := func() policyView {
		var list []policyView
		admin.GetJSON("/api/v1/admin/tag-policies", &list).mustStatus(t, http.StatusOK, "list policies")
		for _, item := range list {
			if item.TagID == string(tag) {
				return item
			}
		}
		t.Fatalf("策略 %s 不在列表里（%+v）", tag, list)
		return policyView{}
	}
	put := func(groups []string, ifMatch string) int {
		hdr := map[string]string{}
		if ifMatch != "" {
			hdr["If-Match"] = ifMatch
		}
		return admin.DoH(http.MethodPut, "/api/v1/admin/tag-policies/"+string(tag),
			map[string]any{"groupIds": groups}, hdr).Status
	}

	// 1) 首次写入（不带 If-Match = 无条件覆盖，允许从"还没有策略"起步）。
	if code := put([]string{string(groupA)}, ""); code != http.StatusNoContent {
		t.Fatalf("首次 PUT status=%d want 204", code)
	}
	v1 := readPolicy()
	if v1.Version == 0 {
		t.Fatal("GET 必须下发 version（微秒版本号），否则客户端无法构造 If-Match")
	}
	if len(v1.GroupIDs) != 1 || v1.GroupIDs[0] != string(groupA) {
		t.Fatalf("首次写入的组不对: %+v", v1)
	}

	// 2) 带正确版本可以写，且版本必须推进（同一微秒内两次写也必须变）。
	etag := fmt.Sprintf(`"p-%s-%d"`, tag, v1.Version)
	if code := put([]string{string(groupB)}, etag); code != http.StatusNoContent {
		t.Fatalf("带正确 If-Match 的 PUT status=%d want 204", code)
	}
	v2 := readPolicy()
	if v2.Version == v1.Version {
		t.Fatalf("写入后版本没变（%d）：CAS 永远不会失败，If-Match 形同虚设", v1.Version)
	}
	if len(v2.GroupIDs) != 1 || v2.GroupIDs[0] != string(groupB) {
		t.Fatalf("第二次写入的组不对: %+v", v2)
	}

	// 3) 陈旧版本必须 412，且策略内容不变（这正是"撤销被静默回滚"的防线）。
	if code := put([]string{string(groupA)}, etag); code != http.StatusPreconditionFailed {
		t.Fatalf("陈旧 If-Match 的 PUT status=%d want 412", code)
	}
	v3 := readPolicy()
	if v3.Version != v2.Version {
		t.Fatalf("412 之后版本变了: %d → %d", v2.Version, v3.Version)
	}
	if len(v3.GroupIDs) != 1 || v3.GroupIDs[0] != string(groupB) {
		t.Fatalf("412 之后策略被改了（丢失更新的反面：不该写却写了）: %+v", v3)
	}

	// 4) "我认为这条策略还不存在"（version=0）与"没带 If-Match"必须可区分：
	//    策略已存在时带 0 必须 412，而不是当成无条件覆盖。
	if code := put([]string{string(groupA)}, fmt.Sprintf(`"p-%s-0"`, tag)); code != http.StatusPreconditionFailed {
		t.Fatalf("期望不存在的 If-Match status=%d want 412", code)
	}
}
