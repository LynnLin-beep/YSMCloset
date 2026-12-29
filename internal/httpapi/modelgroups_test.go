package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// 模型组管理端点挂在 /admin/model-groups 下（不是 /admin/groups）。
//
// 为什么：/admin/groups 的三个操作已经是 ACL 用户组（GET 列表、POST 建组、
// PUT members 整体替换成员）。同一个路径段同时表示"ACL 用户组"和"同一模型的
// 多个版本"会让两条契约无法区分，改任何人都要动另一方的客户端。
// 类型上也是两回事：domain.Group（ACL）vs domain.ModelGroup（版本组）。

// TestListModelGroupsReturnsGroups 断言管理员组列表的响应形状。
func TestListModelGroupsReturnsGroups(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.listModelGroupsFn = func(context.Context, domain.Principal) ([]domain.ModelGroup, error) {
		return []domain.ModelGroup{
			{ID: "g1", GroupKey: "小狐", Title: "小狐", Manual: true, MemberCount: 3},
		}, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/admin/model-groups", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	body := decodeJSON[[]domain.ModelGroup](t, rec)
	if len(body) != 1 || body[0].ID != "g1" || body[0].MemberCount != 3 {
		t.Fatalf("groups = %+v", body)
	}
}

// TestListModelGroupsForbidden 断言非管理员 → 403（组统计不做可见性收敛，
// 放开给编辑者等于用组统计绕开 ACL；判定在用例层，handler 只映射）。
func TestListModelGroupsForbidden(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(domain.Principal{UserID: "u1", Role: domain.RoleEditor, Active: true})
	svc.listModelGroupsFn = func(context.Context, domain.Principal) ([]domain.ModelGroup, error) {
		return nil, domain.ErrForbidden
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/admin/model-groups", "", sessionCookie("s"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "FORBIDDEN" {
		t.Errorf("code = %q, want FORBIDDEN", body.Code)
	}
}

// TestMergeModelGroupDuplicateVersion409 断言「并入后同组出现相同版本号」的对外码。
//
// 用例层返回专用哨兵 domain.ErrDuplicateVersion（它包了一层 ErrConflict），
// classify 在通用 ErrConflict 之前翻译成 DUPLICATE_VERSION：具体码由用例层决定，
// 与"哪个处理器调用了哪个用例"无关（handler 不再做宽匹配）。
func TestMergeModelGroupDuplicateVersion409(t *testing.T) {
	var gotGroupID domain.ModelGroupID
	var gotModelIDs []domain.ModelID
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.mergeGroupFn = func(_ context.Context, _ domain.Principal, groupID domain.ModelGroupID, modelIDs []domain.ModelID) error {
		gotGroupID, gotModelIDs = groupID, modelIDs
		return domain.ErrDuplicateVersion
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/members",
		`{"modelIds":["m1","m2"]}`, authed()...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "DUPLICATE_VERSION" {
		t.Errorf("code = %q, want DUPLICATE_VERSION", body.Code)
	}
	if gotGroupID != "g1" {
		t.Errorf("groupID = %q, want g1", gotGroupID)
	}
	if len(gotModelIDs) != 2 || gotModelIDs[0] != "m1" || gotModelIDs[1] != "m2" {
		t.Errorf("modelIDs = %v", gotModelIDs)
	}
}

// TestMergeModelGroupBareConflict409 断言并入路径上的**裸** domain.ErrConflict
// 不会被误报成 DUPLICATE_VERSION。
//
// 这条与上一条互为对照：若 merge 处理器（或 classify）用宽匹配把"是 ErrConflict
// 就报版本号重复"，将来 MergeGroup 新增任何冲突来源（例如批次上限、权限边界）
// 都会给出错误的处置指引——客户端会去改一个本来没问题的版本号。
func TestMergeModelGroupBareConflict409(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.mergeGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
		return domain.ErrConflict
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/members",
		`{"modelIds":["m1"]}`, authed()...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "CONFLICT" {
		t.Errorf("code = %q, want CONFLICT（裸 ErrConflict 不得被报成 DUPLICATE_VERSION）", body.Code)
	}
}

// TestModelGroupMembersRejectsNullModelIDs 断言 `{"modelIds":null}` 是 422 而不是空操作。
//
// null 与缺失同形：两者都没有表达"这些模型"的意图。若当成空数组放行，
// 客户端的一个序列化 bug（nil slice → null）会静默变成"什么都没做"的成功响应。
func TestModelGroupMembersRejectsNullModelIDs(t *testing.T) {
	for _, path := range []string{
		"/api/v1/admin/model-groups/g1/members",
		"/api/v1/admin/model-groups/g1/split",
	} {
		t.Run(path, func(t *testing.T) {
			svc := &fakeService{}
			svc.principalFn = allowPrincipal(testAdmin())
			svc.mergeGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
				t.Error("modelIds=null 不应触达用例层")
				return nil
			}
			svc.splitGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
				t.Error("modelIds=null 不应触达用例层")
				return nil
			}
			h := httpapi.New(svc, httpapi.Config{})

			rec := serve(h, http.MethodPost, path, `{"modelIds":null}`, authed()...)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
			}
			body := decodeError(t, rec)
			if len(body.Details) != 1 || body.Details[0].Field != "modelIds" {
				t.Fatalf("details = %+v, want [{modelIds ...}]", body.Details)
			}
		})
	}
}

// TestSplitModelGroupConflict409 断言拆出非成员 → 409 通用 CONFLICT。
//
// 与 DUPLICATE_VERSION 区分开：前端对前者的处置是"刷新组列表"，对后者是
// "改其中一个版本号"；两者都给 CONFLICT 会让提示变成无用文案。
func TestSplitModelGroupConflict409(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.splitGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
		return domain.ErrConflict
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/split",
		`{"modelIds":["m9"]}`, authed()...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "CONFLICT" {
		t.Errorf("code = %q, want CONFLICT", body.Code)
	}
}

// TestMergeModelGroupRequiresModelIds 断言 body 缺 modelIds → 422（空数组是合法空操作）。
func TestMergeModelGroupRequiresModelIds(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.mergeGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
		return nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/members", `{}`, authed()...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
	body := decodeError(t, rec)
	if body.Code != "VALIDATION_FAILED" || len(body.Details) != 1 || body.Details[0].Field != "modelIds" {
		t.Fatalf("body = %+v", body)
	}

	// 空数组是合法的"什么都不并入"：不建组、不写审计（用例层判定），handler 放行。
	rec = serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/members", `{"modelIds":[]}`, authed()...)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("空数组 status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestRenameModelGroupPassesTitle 断言改名把 title 透传给用例层，并返回 204。
func TestRenameModelGroupPassesTitle(t *testing.T) {
	var gotTitle string
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.renameGroupFn = func(_ context.Context, _ domain.Principal, _ domain.ModelGroupID, title string) error {
		gotTitle = title
		return nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPatch, "/api/v1/admin/model-groups/g1", `{"title":"小狐（新）"}`, authed()...)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	if gotTitle != "小狐（新）" {
		t.Errorf("title = %q", gotTitle)
	}
}

// TestRenameModelGroupRequiresTitle 断言缺 title → 422（空白与超长由用例层判，同为 422）。
func TestRenameModelGroupRequiresTitle(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.renameGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, string) error {
		return nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPatch, "/api/v1/admin/model-groups/g1", `{}`, authed()...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
	body := decodeError(t, rec)
	if len(body.Details) != 1 || body.Details[0].Field != "title" || body.Details[0].Reason != "REQUIRED" {
		t.Fatalf("details = %+v, want [{title REQUIRED}]", body.Details)
	}
}

// TestModelGroupRoutesDoNotCollideWithACLStatuses 断言两条契约各走各的处理器：
// /admin/groups 仍是 ACL 用户组（domain.Group），/admin/model-groups 才是模型组。
func TestModelGroupRoutesDoNotCollideWithACLStatuses(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.groupsFn = func(context.Context, domain.Principal) ([]domain.Group, error) {
		return []domain.Group{{ID: "acl-g", Name: "审核员"}}, nil
	}
	svc.listModelGroupsFn = func(context.Context, domain.Principal) ([]domain.ModelGroup, error) {
		return []domain.ModelGroup{{ID: "model-g", Title: "小狐"}}, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	acl := serve(h, http.MethodGet, "/api/v1/admin/groups", "", sessionCookie("s"))
	if acl.Code != http.StatusOK {
		t.Fatalf("ACL 组列表 status = %d, want 200", acl.Code)
	}
	if body := acl.Body.String(); !strings.Contains(body, "acl-g") || strings.Contains(body, "model-g") {
		t.Fatalf("GET /admin/groups 应为 ACL 用户组: %s", body)
	}

	models := serve(h, http.MethodGet, "/api/v1/admin/model-groups", "", sessionCookie("s"))
	if models.Code != http.StatusOK {
		t.Fatalf("模型组列表 status = %d, want 200", models.Code)
	}
	if body := models.Body.String(); !strings.Contains(body, "model-g") || strings.Contains(body, "acl-g") {
		t.Fatalf("GET /admin/model-groups 应为模型组: %s", body)
	}
}
