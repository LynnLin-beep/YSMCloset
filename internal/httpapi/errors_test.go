package httpapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// newAdminHandler 返回「已认证管理员」的 handler 与 fake，供错误分支用例复用。
func newAdminHandler(t *testing.T, cfg httpapi.Config) (*fakeService, http.Handler) {
	t.Helper()
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	h := httpapi.New(svc, cfg)
	return svc, h
}

func TestUnauthenticated401(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/me", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	body := decodeError(t, rec)
	if body.Code != "UNAUTHORIZED" || body.RequestID == "" {
		t.Fatalf("unexpected error body: %+v", body)
	}
	if svc.called("Account") {
		t.Error("未认证请求不应触达用例层")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
}

func TestInvalidSession401(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		return nil, domain.ErrUnauthorized
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/me", "", sessionCookie("bad"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if svc.called("Account") {
		t.Error("会话无效时不应触达用例层")
	}
}

func TestForbidden403(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(domain.Principal{UserID: "u1", Role: domain.RoleViewer, Active: true})
	svc.rootsFn = func(context.Context, domain.Principal) ([]domain.Root, error) {
		return nil, domain.ErrForbidden
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/admin/roots", "", sessionCookie("s"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if body := decodeError(t, rec); body.Code != "FORBIDDEN" {
		t.Errorf("code = %q, want FORBIDDEN", body.Code)
	}
}

// TestInvisibleResourceIs404WithoutLeak 覆盖设计稿 §4.2：不可见与不存在统一 404，
// 响应体不得包含任何存在性线索（模型 ID、区分性文案）。
func TestInvisibleResourceIs404WithoutLeak(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	const hiddenID = "m-secret-hidden-model"
	svc.detailFn = func(context.Context, domain.Principal, domain.ModelID) (*domain.ModelDetail, error) {
		return nil, domain.ErrNotFound
	}
	rec := serve(h, http.MethodGet, "/api/v1/models/"+hiddenID, "", sessionCookie("s"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	body := decodeError(t, rec)
	if body.Code != "NOT_FOUND" {
		t.Errorf("code = %q, want NOT_FOUND", body.Code)
	}
	lowered := strings.ToLower(rec.Body.String())
	for _, leak := range []string{"secret", "hidden", "permission", "policy", "group", "denied", "存在", "不可见"} {
		if strings.Contains(lowered, leak) {
			t.Errorf("404 响应体泄漏存在性线索 %q: %s", leak, rec.Body.String())
		}
	}
}

func TestCursorStale409(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.searchFn = func(context.Context, domain.Principal, app.SearchRequest) (*app.SearchResult, error) {
		return nil, domain.ErrCursorStale
	}
	rec := serve(h, http.MethodGet, "/api/v1/models?cursor=stale", "", sessionCookie("s"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
	if body := decodeError(t, rec); body.Code != "CURSOR_STALE" {
		t.Errorf("code = %q, want CURSOR_STALE", body.Code)
	}
}

func TestPreconditionFailed412(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.patchModelFn = func(context.Context, domain.Principal, domain.ModelID, int64, app.PatchRequest) (*domain.ModelDetail, error) {
		return nil, domain.ErrPreconditionFailed
	}
	opts := append(authed(), header("If-Match", `"m-m1-4"`))
	rec := serve(h, http.MethodPatch, "/api/v1/models/m1", `{"displayName":"x"}`, opts...)
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("status = %d, want 412 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "PRECONDITION_FAILED" {
		t.Errorf("code = %q, want PRECONDITION_FAILED", body.Code)
	}
}

func TestPayloadTooLarge413(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.createGroupFn = func(context.Context, domain.Principal, string) (*domain.Group, error) {
		return &domain.Group{ID: "g1", Name: "x"}, nil
	}
	big := `{"name":"` + strings.Repeat("a", 2<<20) + `"}`
	rec := serve(h, http.MethodPost, "/api/v1/admin/groups", big, authed()...)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "PAYLOAD_TOO_LARGE" {
		t.Errorf("code = %q, want PAYLOAD_TOO_LARGE", body.Code)
	}
	if svc.called("CreateGroup") {
		t.Error("超大请求体不应触达用例层")
	}
}

func TestValidationFailed422CarriesDetails(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.searchFn = func(context.Context, domain.Principal, app.SearchRequest) (*app.SearchResult, error) {
		return nil, domain.NewValidation(domain.FieldError{Field: "q", Reason: "TOO_LONG"})
	}
	rec := serve(h, http.MethodGet, "/api/v1/models?q=x", "", sessionCookie("s"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	body := decodeError(t, rec)
	if body.Code != "VALIDATION_FAILED" {
		t.Fatalf("code = %q, want VALIDATION_FAILED", body.Code)
	}
	if len(body.Details) != 1 || body.Details[0].Field != "q" || body.Details[0].Reason != "TOO_LONG" {
		t.Fatalf("details = %+v, want [{q TOO_LONG}]", body.Details)
	}
}

func TestInternalError500DoesNotLeak(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.accountFn = func(context.Context, domain.Principal) (*app.Account, error) {
		return nil, errors.New("secret-internal-detail: sqlite disk I/O error at /data/private/db")
	}
	rec := serve(h, http.MethodGet, "/api/v1/me", "", sessionCookie("s"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "secret-internal-detail") || strings.Contains(raw, "/data/private/db") {
		t.Fatalf("500 响应体回显了内部错误文本: %s", raw)
	}
	if body := decodeError(t, rec); body.Code != "INTERNAL" {
		t.Errorf("code = %q, want INTERNAL", body.Code)
	}
}

func TestRateLimited429(t *testing.T) {
	svc := &fakeService{}
	svc.loginFn = func(_ context.Context, username, password string) (*app.LoginResult, error) {
		return nil, domain.ErrUnauthorized
	}
	h := httpapi.New(svc, httpapi.Config{LoginRatePerSecond: 0.0001, LoginBurst: 1})
	opts := []requestOpt{remoteAddr("203.0.113.9:5555"), origin("http://example.com")}
	first := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"amy","password":"pw"}`, opts...)
	if first.Code != http.StatusUnauthorized {
		t.Fatalf("first status = %d, want 401", first.Code)
	}
	second := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"amy","password":"pw"}`, opts...)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429 (body=%s)", second.Code, second.Body.String())
	}
	if body := decodeError(t, second); body.Code != "RATE_LIMITED" {
		t.Errorf("code = %q, want RATE_LIMITED", body.Code)
	}
	// 限速按「用户名 + 远端」分桶：换远端应不受影响。
	other := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"amy","password":"pw"}`,
		remoteAddr("198.51.100.4:9999"), origin("http://example.com"))
	if other.Code != http.StatusUnauthorized {
		t.Errorf("不同远端 status = %d, want 401", other.Code)
	}
	// 同一远端换用户名也应不受影响。
	otherUser := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"bob","password":"pw"}`, opts...)
	if otherUser.Code != http.StatusUnauthorized {
		t.Errorf("不同用户名 status = %d, want 401", otherUser.Code)
	}
}

// TestDomainConflict409 断言用例层的通用 domain.ErrConflict 映射到 409 CONFLICT。
//
// ErrConflict 专指"资源当前状态不允许该操作"（如拆出非成员），与 412（If-Match 不匹配）
// 严格分开：409 重发同样请求仍失败，412 刷新后重发即可成功——前端提示不同。
func TestDomainConflict409(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.splitGroupFn = func(context.Context, domain.Principal, domain.ModelGroupID, []domain.ModelID) error {
		return domain.ErrConflict
	}
	rec := serve(h, http.MethodPost, "/api/v1/admin/model-groups/g1/split", `{"modelIds":["m1"]}`, authed()...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "CONFLICT" {
		t.Errorf("code = %q, want CONFLICT", body.Code)
	}
}

// TestDomainPayloadTooLarge413 断言 domain.ErrPayloadTooLarge（响应规模上限）与包内私有
// 哨兵 errPayloadTooLarge（请求体上限）落在同一状态码与错误码上。
//
// 方向不同但对外同形：一个是"你发的太大"，一个是"要给的太大"，
// 客户端处置都是"分页/缩小再试"；两个码名会让前端出现第二个真相。
func TestDomainPayloadTooLarge413(t *testing.T) {
	svc, h := newAdminHandler(t, httpapi.Config{})
	svc.searchFn = func(context.Context, domain.Principal, app.SearchRequest) (*app.SearchResult, error) {
		return nil, domain.ErrPayloadTooLarge
	}
	rec := serve(h, http.MethodGet, "/api/v1/models", "", sessionCookie("s"))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "PAYLOAD_TOO_LARGE" {
		t.Errorf("code = %q, want PAYLOAD_TOO_LARGE", body.Code)
	}
}

// TestLoginRateLimitPerSourceIgnoresUsernameRotation 钉住登录限速的**第二层**。
//
// 事故形状：桶键是「用户名|远端」，而用户名由请求方决定 ⇒ 换一个用户名就得到一个满桶，
// 单 IP 可以用随机用户名无限尝试；而每次尝试只要走到口令校验就要付一次完整 Argon2id
// （t=3、m=64 MiB、p=2）——未认证即可打满内存与 CPU，同时也让"按账号限速"防不住喷洒。
// 第二层的桶键只有远端地址，轮换用户名会立刻撞墙。
func TestLoginRateLimitPerSourceIgnoresUsernameRotation(t *testing.T) {
	svc := &fakeService{}
	svc.loginFn = func(_ context.Context, username, password string) (*app.LoginResult, error) {
		return nil, domain.ErrUnauthorized
	}
	// 第一层放宽到几乎无限，单独检验第二层。
	h := httpapi.New(svc, httpapi.Config{
		LoginRatePerSecond:   1000,
		LoginBurst:           1000,
		LoginIPRatePerSecond: 0.0001,
		LoginIPBurst:         3,
	})
	src := remoteAddr("203.0.113.9:5555")
	org := origin("http://example.com")

	// 同一个来源、三个**不同**用户名：都还在突发额度内。
	for i := 1; i <= 3; i++ {
		body := fmt.Sprintf(`{"username":"rotating-%d","password":"pw"}`, i)
		if rec := serve(h, http.MethodPost, "/api/v1/sessions", body, src, org); rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次 status=%d want 401（body=%s）", i, rec.Code, rec.Body.String())
		}
	}
	// 第四个：即使换成一个全新的用户名，也必须被第二层挡住。
	if rec := serve(h, http.MethodPost, "/api/v1/sessions",
		`{"username":"brand-new-name","password":"pw"}`, src, org); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("轮换用户名后 status=%d want 429（第二层没生效，单 IP 可无限刷 Argon2id）", rec.Code)
	}
	// 换来源仍可尝试：第二层按来源分桶，不该牵连其他客户端。
	if rec := serve(h, http.MethodPost, "/api/v1/sessions",
		`{"username":"rotating-1","password":"pw"}`, remoteAddr("198.51.100.4:9999"), org); rec.Code != http.StatusUnauthorized {
		t.Fatalf("另一个来源 status=%d want 401（限速按来源分桶）", rec.Code)
	}
}
