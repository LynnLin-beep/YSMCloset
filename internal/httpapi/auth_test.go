package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

const plainToken = "opaque-session-token-value"

func loginFixture(t *testing.T, cfg httpapi.Config) (*fakeService, http.Handler) {
	t.Helper()
	svc := &fakeService{}
	exp := time.Now().Add(12 * time.Hour)
	svc.loginFn = func(context.Context, string, string) (*app.LoginResult, error) {
		return &app.LoginResult{Token: plainToken, ExpiresAt: exp, Principal: testAdmin()}, nil
	}
	svc.accountFn = func(context.Context, domain.Principal) (*app.Account, error) {
		return accountFor(testAdmin()), nil
	}
	return svc, httpapi.New(svc, cfg)
}

func cookieByName(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestLoginSetsSessionCookie(t *testing.T) {
	_, h := loginFixture(t, httpapi.Config{})
	rec := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"root","password":"pw"}`,
		origin("http://example.com"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()

	sess := cookieByName(cookies, "ysmcloset_session")
	if sess == nil {
		t.Fatal("缺少 ysmcloset_session Cookie")
	}
	if sess.Value != plainToken {
		t.Errorf("cookie 值 = %q, want 令牌", sess.Value)
	}
	if !sess.HttpOnly {
		t.Error("ysmcloset_session 必须 HttpOnly")
	}
	if sess.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", sess.SameSite)
	}
	if sess.Path != "/" {
		t.Errorf("Path = %q, want /", sess.Path)
	}
	if sess.Secure {
		t.Error("明文 loopback 模式默认不应 Secure")
	}

	csrf := cookieByName(cookies, "ysmcloset_csrf")
	if csrf == nil {
		t.Fatal("缺少 ysmcloset_csrf Cookie")
	}
	if csrf.HttpOnly {
		t.Error("ysmcloset_csrf 必须可被同源脚本读取（用于双提交）")
	}

	// 主体只经 Cookie 下发：响应体不能回显令牌。
	if strings.Contains(rec.Body.String(), plainToken) {
		t.Fatal("响应体回显了会话令牌")
	}

	account := decodeJSON[struct {
		User struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Role     string `json:"role"`
			Active   bool   `json:"active"`
		} `json:"user"`
		Groups      []struct{ ID, Name string } `json:"groups"`
		PolicyEpoch int64                       `json:"policyEpoch"`
	}](t, rec)
	if account.User.ID != "u-admin" || account.User.Role != "admin" || !account.User.Active {
		t.Fatalf("unexpected account: %+v", account)
	}
	if account.Groups == nil {
		t.Fatal("groups 不能是 null（契约要求数组）")
	}
	if account.PolicyEpoch != 3 {
		t.Errorf("policyEpoch = %d, want 3", account.PolicyEpoch)
	}
}

// TestLoginSecureCookieWhenHTTPS 断言 HTTPS 部署下 Cookie 带 Secure。
func TestLoginSecureCookieWhenHTTPS(t *testing.T) {
	_, h := loginFixture(t, httpapi.Config{CookieSecure: true})
	rec := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"root","password":"pw"}`,
		origin("http://example.com"))
	sess := cookieByName(rec.Result().Cookies(), "ysmcloset_session")
	if sess == nil || !sess.Secure {
		t.Fatalf("HTTPS 模式下 ysmcloset_session 必须带 Secure: %+v", sess)
	}
}

func TestLoginBadCredentials401(t *testing.T) {
	svc := &fakeService{}
	svc.loginFn = func(context.Context, string, string) (*app.LoginResult, error) {
		return nil, domain.ErrUnauthorized
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"root","password":"bad"}`,
		origin("http://example.com"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("登录失败不应下发 Cookie")
	}
}

// TestLoginMalformedBody422 断言请求体校验失败返回 422 而不是 400/500。
func TestLoginMalformedBody422(t *testing.T) {
	_, h := loginFixture(t, httpapi.Config{})
	for _, body := range []string{`{}`, `{"username":"a"}`, `{"username":"a","password":"b","extra":1}`, `not-json`} {
		rec := serve(h, http.MethodPost, "/api/v1/sessions", body, origin("http://example.com"))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%q status = %d, want 422 (resp=%s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestLogoutClearsCookie(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.logoutFn = func(_ context.Context, token string) error {
		if token != "session-token" {
			t.Errorf("logout token = %q", token)
		}
		return nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodDelete, "/api/v1/sessions/current", "",
		sessionCookie("session-token"), csrfCookie("csrf-token"), header("X-CSRF-Token", "csrf-token"),
		origin("http://example.com"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}
	sess := cookieByName(rec.Result().Cookies(), "ysmcloset_session")
	if sess == nil || sess.Value != "" || sess.MaxAge >= 0 {
		t.Fatalf("注销必须清空 Cookie: %+v", sess)
	}
}

func TestMeReturnsAccountAndIssuesCSRFCookie(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.accountFn = func(context.Context, domain.Principal) (*app.Account, error) {
		return accountFor(testAdmin()), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/me", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	csrf := cookieByName(rec.Result().Cookies(), "ysmcloset_csrf")
	if csrf == nil || csrf.Value == "" {
		t.Fatal("已认证的 GET /me 应确保下发 ysmcloset_csrf（供后续写请求双提交）")
	}
}

// TestSessionCookieRejectedWhenInactive 断言禁用账户的会话按未认证处理。
func TestSessionCookieRejectedWhenInactive(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		return nil, domain.ErrUnauthorized
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/me", "", sessionCookie("s"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("未认证响应不应下发 Cookie")
	}
}

// TestLoginRevokesSessionWhenAccountFetchFails 断言 Login 成功后若 Account 失败会立即吊销孤儿会话。
func TestLoginRevokesSessionWhenAccountFetchFails(t *testing.T) {
	var revokedToken string
	svc := &fakeService{
		loginFn: func(context.Context, string, string) (*app.LoginResult, error) {
			return &app.LoginResult{Token: "orphan-tok", Principal: testAdmin()}, nil
		},
		accountFn: func(context.Context, domain.Principal) (*app.Account, error) {
			return nil, errors.New("db hiccup")
		},
		logoutFn: func(_ context.Context, tok string) error {
			revokedToken = tok
			return nil
		},
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"admin","password":"secret"}`, origin("http://example.com"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if revokedToken != "orphan-tok" {
		t.Fatalf("revokedToken = %q, want orphan-tok", revokedToken)
	}
}
