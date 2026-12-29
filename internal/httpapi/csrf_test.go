package httpapi_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// okDetail 是 PATCH /models/{id} 的成功返回。
func okDetail(id domain.ModelID, rowVersion int64) *domain.ModelDetail {
	d := &domain.ModelDetail{SourceID: "s1", SourceStatus: domain.SourceActive}
	d.ID = id
	d.DisplayName = "小狐"
	d.State = domain.ModelPublished
	d.RowVersion = rowVersion
	return d
}

// TestCSRFRequiresToken 覆盖 CSRF 三种情形：缺 token、错 Origin、正确 token。
func TestCSRFRequiresToken(t *testing.T) {
	cases := []struct {
		name       string
		opts       []requestOpt
		wantStatus int
		wantCode   string
	}{
		{
			name: "缺 X-CSRF-Token",
			opts: []requestOpt{
				sessionCookie("session-token"),
				csrfCookie("csrf-token"),
				origin("http://example.com"),
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "FORBIDDEN",
		},
		{
			name: "header 与 Cookie 不一致",
			opts: []requestOpt{
				sessionCookie("session-token"),
				csrfCookie("csrf-token"),
				header("X-CSRF-Token", "other-token"),
				origin("http://example.com"),
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "FORBIDDEN",
		},
		{
			name: "Origin 不同源",
			opts: []requestOpt{
				sessionCookie("session-token"),
				csrfCookie("csrf-token"),
				header("X-CSRF-Token", "csrf-token"),
				origin("http://evil.example"),
			},
			wantStatus: http.StatusForbidden,
			wantCode:   "FORBIDDEN",
		},
		{
			name:       "正确 token 与同源",
			opts:       authed(),
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeService{}
			svc.principalFn = allowPrincipal(testAdmin())
			svc.patchModelFn = func(context.Context, domain.Principal, domain.ModelID, int64, app.PatchRequest) (*domain.ModelDetail, error) {
				return okDetail("m1", 5), nil
			}
			h := httpapi.New(svc, httpapi.Config{})
			opts := append(tc.opts, header("If-Match", `"m-m1-4"`))
			rec := serve(h, http.MethodPatch, "/api/v1/models/m1", `{"displayName":"x"}`, opts...)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				if body := decodeError(t, rec); body.Code != tc.wantCode {
					t.Errorf("code = %q, want %q", body.Code, tc.wantCode)
				}
				if svc.called("PatchModel") {
					t.Error("CSRF 校验失败时不应触达用例层")
				}
			}
		})
	}
}

// TestCSRFNotRequiredForReads 断言 GET 不需要 CSRF token。
func TestCSRFNotRequiredForReads(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.detailFn = func(context.Context, domain.Principal, domain.ModelID) (*domain.ModelDetail, error) {
		return okDetail("m1", 1), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/models/m1", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestCSRFAllowedOrigin 断言显式配置的可信反代 Origin 被接受（同机 HTTPS 反代场景）。
func TestCSRFAllowedOrigin(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.createGroupFn = func(context.Context, domain.Principal, string) (*domain.Group, error) {
		return &domain.Group{ID: "g1", Name: "family"}, nil
	}
	h := httpapi.New(svc, httpapi.Config{AllowedOrigins: []string{"https://ysmcloset.example"}})
	opts := []requestOpt{
		sessionCookie("s"),
		csrfCookie("c"),
		header("X-CSRF-Token", "c"),
		origin("https://ysmcloset.example"),
	}
	rec := serve(h, http.MethodPost, "/api/v1/admin/groups", `{"name":"family"}`, opts...)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestLoginOriginChecked 断言登录也做 Origin 校验（防登录 CSRF），但不要求 CSRF token。
func TestLoginOriginChecked(t *testing.T) {
	svc := &fakeService{}
	svc.loginFn = func(context.Context, string, string) (*app.LoginResult, error) {
		return nil, domain.ErrUnauthorized
	}
	svc.accountFn = func(context.Context, domain.Principal) (*app.Account, error) {
		return accountFor(testAdmin()), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodPost, "/api/v1/sessions", `{"username":"a","password":"b"}`,
		origin("http://evil.example"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if svc.called("Login") {
		t.Error("Origin 不合法时不应触达用例层")
	}
}

// TestUnauthenticatedWriteGets401Not403 锁定中间件顺序：未认证的写请求先得到 401，
// 不能让「缺 CSRF token」的 403 抢先，否则会把「未登录」与「CSRF 失败」混为一谈。
func TestUnauthenticatedWriteGets401Not403(t *testing.T) {
	svc := &fakeService{} // 未设置 principalFn：任何会话都无效
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodPatch, "/api/v1/models/m1", `{"displayName":"x"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "UNAUTHORIZED" {
		t.Fatalf("code = %q, want UNAUTHORIZED", body.Code)
	}
}
