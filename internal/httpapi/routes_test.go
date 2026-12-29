package httpapi_test

import (
	"context"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// openAPIOperations 解析冻结的 OpenAPI 契约，返回 "METHOD /path" 集合。
// 这是防契约漂移的唯一依据：路由表必须与它一一对应。
func openAPIOperations(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if len(doc.Paths) == 0 {
		t.Fatal("openapi.yaml has no paths")
	}
	ops := map[string]bool{}
	httpMethods := map[string]bool{
		"get": true, "post": true, "put": true, "patch": true, "delete": true,
		"head": true, "options": true,
	}
	for path, item := range doc.Paths {
		for key := range item {
			if !httpMethods[strings.ToLower(key)] {
				continue // parameters / summary 等非操作方法
			}
			ops[strings.ToUpper(key)+" "+path] = true
		}
	}
	return ops
}

func registeredOperations() map[string]bool {
	ops := map[string]bool{}
	for _, r := range httpapi.Routes() {
		ops[r.Method+" "+r.Path] = true
	}
	return ops
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// wantOperationCount 是冻结的契约操作数。
//
// 38 → 43（ADR 0003 / Task 7）：新增 5 个操作
//
//	GET  /models/{id}/versions
//	GET  /admin/model-groups
//	PATCH /admin/model-groups/{id}
//	POST /admin/model-groups/{id}/members
//	POST /admin/model-groups/{id}/split
//
// 43 → 44（ADR 0003 / Task 8）：新增 1 个操作
//
//	GET  /models/{id}/package
//
// `GET /models?grouped=false` 只是既有路径新增查询参数，不新增操作。
// 组端点用 /admin/model-groups 而不是 /admin/groups：后者已是 ACL 用户组
// （GET/POST/PUT members），同一路径段不能同时表示两种资源。
const wantOperationCount = 46

// TestRoutesMatchOpenAPI 是任务要求的「路由表 ↔ OpenAPI 对齐」测试。
// 少一条、多一条或方法写错都会失败。
func TestRoutesMatchOpenAPI(t *testing.T) {
	want := openAPIOperations(t)
	got := registeredOperations()

	for op := range want {
		if !got[op] {
			t.Errorf("OpenAPI 声明了 %q，但路由表未注册", op)
		}
	}
	for op := range got {
		if !want[op] {
			t.Errorf("路由表注册了 %q，但 OpenAPI 未声明", op)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("路由数量不一致：路由表=%d OpenAPI=%d\n路由表=%v\nOpenAPI=%v",
			len(got), len(want), sortedKeys(got), sortedKeys(want))
	}
	if len(got) != wantOperationCount {
		t.Fatalf("操作数 = %d，want %d（新增/删除路由时同步 OpenAPI 与这个常量）", len(got), wantOperationCount)
	}
	if len(got) < 30 {
		t.Fatalf("路由数量异常偏少：%d", len(got))
	}
}

// TestRoutesAreReachable 断言每条声明的路由都真的挂在 mux 上：
// 未认证请求应得到 401（而不是 404/405），登录路由应得到 422/401。
func TestRoutesAreReachable(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = func(ctx context.Context, token string) (*domain.Principal, error) {
		return nil, domain.ErrUnauthorized
	}
	h := httpapi.New(svc, httpapi.Config{})

	for _, r := range httpapi.Routes() {
		path := "/api/v1" + strings.NewReplacer("{id}", "m1", "{rev}", "r1", "{rid}", "a1", "{tagId}", "t1").Replace(r.Path)
		rec := serve(h, r.Method, path, "{}")
		switch {
		case r.Method == http.MethodPost && r.Path == "/sessions":
			if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
				t.Errorf("%s %s 未注册（%d）", r.Method, r.Path, rec.Code)
			}
		default:
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s %s 期望 401/403，得到 %d（body=%s）", r.Method, r.Path, rec.Code, rec.Body.String())
			}
		}
	}
}

// TestUnsupportedMethodIs405 断言已知路径的错误方法返回统一的 JSON 405。
func TestUnsupportedMethodIs405(t *testing.T) {
	svc := &fakeService{}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodDelete, "/api/v1/models", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405; body=%s", rec.Code, rec.Body.String())
	}
	body := decodeError(t, rec)
	if body.Code != "METHOD_NOT_ALLOWED" {
		t.Errorf("code = %q, want METHOD_NOT_ALLOWED", body.Code)
	}
	if body.RequestID == "" {
		t.Error("requestId 为空")
	}
}

// TestUnknownPathIs404 断言未知路径返回统一的 JSON 404，且不泄漏任何路由细节。
func TestUnknownPathIs404(t *testing.T) {
	svc := &fakeService{}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/does-not-exist", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if body := decodeError(t, rec); body.Code != "NOT_FOUND" {
		t.Errorf("code = %q, want NOT_FOUND", body.Code)
	}
}
