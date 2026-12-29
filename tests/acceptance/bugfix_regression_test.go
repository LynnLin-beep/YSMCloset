package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestSetGroupMembersRejectsUnknownUser422 确认给组绑定不存在的用户 ID 时返回 422 而不是数据库外键 500。
func TestSetGroupMembersRejectsUnknownUser422(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	var grp domain.Group
	createResp := admin.Do(http.MethodPost, "/api/v1/admin/groups", map[string]any{"name": "restricted-ops"})
	createResp.mustStatus(t, http.StatusCreated, "创建组")
	createResp.Decode(t, &grp)

	putResp := admin.Do(http.MethodPut, "/api/v1/admin/groups/"+string(grp.ID)+"/members", map[string]any{
		"userIds": []string{"usr_nonexistent_999"},
	})
	putResp.mustStatus(t, http.StatusUnprocessableEntity, "未知用户 ID 应返回 422")
}

// TestUpdateUserRoleBumpsPolicyEpoch 确认变更用户角色会递增 policyEpoch，使旧游标与 SSE 订阅立即失效。
func TestUpdateUserRoleBumpsPolicyEpoch(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	targetID := e.seedUser("ops-editor", "editor-pass-123", domain.RoleEditor)
	admin := e.login("admin", "admin-password-123")

	var before struct {
		PolicyEpoch int64 `json:"policyEpoch"`
	}
	admin.GetJSON("/api/v1/me", &before).mustStatus(t, http.StatusOK, "读取初始 /me")

	patchResp := admin.Do(http.MethodPatch, "/api/v1/admin/users/"+string(targetID), map[string]any{
		"role": "viewer",
	})
	patchResp.mustStatus(t, http.StatusOK, "角色降级")

	var after struct {
		PolicyEpoch int64 `json:"policyEpoch"`
	}
	admin.GetJSON("/api/v1/me", &after).mustStatus(t, http.StatusOK, "读取更新后 /me")
	if after.PolicyEpoch <= before.PolicyEpoch {
		t.Fatalf("角色变更未递增 policyEpoch: before=%d after=%d", before.PolicyEpoch, after.PolicyEpoch)
	}
}

// TestReviewCursorValidationAndDecideRedaction 验证：
//  1. 审核队列游标严格绑定主体与代次（跨管理员复用或代次变更均返回 409）；
//  2. DecideReview 在管理员不具备受限标签组权限时同样按列表口径脱敏返回。
func TestReviewCursorValidationAndDecideRedaction(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	e.seedUser("admin2", "admin2-password-123", domain.RoleAdmin)
	admin1 := e.login("admin", "admin-password-123")
	admin2 := e.login("admin2", "admin2-password-123")

	// 创建一个受限分级标签（要求 restricted 组，admin1 不在该组内）。
	var grp domain.Group
	gResp := admin1.Do(http.MethodPost, "/api/v1/admin/groups", map[string]any{"name": "r18-viewers"})
	gResp.mustStatus(t, http.StatusCreated, "创建受限组")
	gResp.Decode(t, &grp)

	restrictedRating := e.seedTag("r18-secret", domain.TagRating)
	admin1.Do(http.MethodPut, "/api/v1/admin/tag-policies/"+string(restrictedRating), map[string]any{
		"groupIds": []string{string(grp.ID)},
	}).mustStatus(t, http.StatusNoContent, "绑定标签策略")

	root := t.TempDir()
	for _, name := range []string{"受限候选A", "受限候选B", "受限候选C"} {
		writePlainModelDir(t, root+"/"+name)
	}
	createRootAndScan(t, e, admin1, root)
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin1.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 3
	}) {
		t.Fatal("ingest 未产出三条待审条目")
	}

	// 1. admin1 拿第一页游标，admin2 复用该游标必须被 409 拒绝。
	first := admin1.Do(http.MethodGet, "/api/v1/admin/reviews?limit=2", nil)
	first.mustStatus(t, http.StatusOK, "admin1 第一页")
	var page1 []domain.ReviewItem
	first.Decode(t, &page1)
	cursor := first.Header.Get("X-Next-Cursor")
	if cursor == "" {
		t.Fatal("第一页缺少 X-Next-Cursor")
	}
	admin2.Do(http.MethodGet, "/api/v1/admin/reviews?limit=2&cursor="+cursor, nil).
		mustStatus(t, http.StatusConflict, "跨用户审核游标必须 409")

	// 2. admin1 用自己不在组的受限分级标签批准第一条：响应必须脱敏。
	decide := admin1.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(page1[0].RevisionID), map[string]any{
		"approve":     true,
		"ratingTagId": string(restrictedRating),
	}, map[string]string{"If-Match": reviewETag(page1[0].RevisionID, page1[0].Version)})
	decide.mustStatus(t, http.StatusOK, "批准受限条目")
	var decided domain.ReviewItem
	decide.Decode(t, &decided)
	if !decided.Redacted {
		t.Fatalf("DecideReview 响应未脱敏：%+v", decided)
	}
	if decided.DisplayName != "" || decided.FormatFamily != "" {
		t.Fatalf("DecideReview 脱敏后仍泄露字段：displayName=%q formatFamily=%q", decided.DisplayName, decided.FormatFamily)
	}

	// 3. 批准已改变目录代次，旧游标再用也必须 409。
	admin1.Do(http.MethodGet, "/api/v1/admin/reviews?limit=2&cursor="+cursor, nil).
		mustStatus(t, http.StatusConflict, "代次变化后旧审核游标必须 409")
}
