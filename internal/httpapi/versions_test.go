package httpapi_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// TestModelVersionsReturnsItems 钉住 GET /models/{id}/versions 的响应形状与透传。
//
// 三条约束：
//   - 响应体必须是 {items: []}（不是裸数组）：后续可能加组级元数据，包一层不用改客户端；
//   - 顺序原样透传：排序口径（version_sort DESC）只在仓储一处，handler 重排会让两处口径迟早分叉；
//   - isCurrent 由用例层按"请求里的 modelID"标好，handler 不得改写。
func TestModelVersionsReturnsItems(t *testing.T) {
	var gotModelID domain.ModelID
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.versionsFn = func(_ context.Context, _ domain.Principal, id domain.ModelID) ([]domain.ModelVersion, error) {
		gotModelID = id
		return []domain.ModelVersion{
			{
				ModelID:      "m-2",
				VersionLabel: "1.10",
				VersionSort:  10010000000,
				State:        domain.ModelPublished,
				Notes:        "需要 YSM 2.5+",
				IsCurrent:    true,
			},
			{
				ModelID:      "m-1",
				VersionLabel: "1.9",
				VersionSort:  1009000000,
				State:        domain.ModelPublished,
			},
		}, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/models/m-2/versions", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if gotModelID != "m-2" {
		t.Errorf("modelID 未透传: %q", gotModelID)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("Cache-Control = %q, want private, no-store", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}

	body := decodeJSON[struct {
		Items []domain.ModelVersion `json:"items"`
	}](t, rec)
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, want 2 (body=%s)", len(body.Items), rec.Body.String())
	}
	// 降序必须由用例层给：1.10 在 1.9 之前（数值键，不是字符串比较）。
	if body.Items[0].VersionLabel != "1.10" || body.Items[1].VersionLabel != "1.9" {
		t.Errorf("顺序被改写: %q, %q", body.Items[0].VersionLabel, body.Items[1].VersionLabel)
	}
	if !body.Items[0].IsCurrent || body.Items[1].IsCurrent {
		t.Errorf("isCurrent 被改写: %+v", body.Items)
	}
	if body.Items[0].Notes != "需要 YSM 2.5+" {
		t.Errorf("notes 未透传: %q", body.Items[0].Notes)
	}
}

// TestModelVersionsEmptyIsArray 断言空集合序列化为 []。
//
// 契约里 items 是 required 数组：Go 的 nil slice 会变成 null，前端 .map 直接炸。
func TestModelVersionsEmptyIsArray(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.versionsFn = func(context.Context, domain.Principal, domain.ModelID) ([]domain.ModelVersion, error) {
		return nil, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/models/m1/versions", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != `{"items":[]}` {
		t.Fatalf("body = %s, want {\"items\":[]}", got)
	}
}

// TestModelVersionsNotFound 断言不可见/不存在统一 404（用例层先 Detail 再取版本）。
func TestModelVersionsNotFound(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.versionsFn = func(context.Context, domain.Principal, domain.ModelID) ([]domain.ModelVersion, error) {
		return nil, domain.ErrNotFound
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/models/m-secret/versions", "", sessionCookie("s"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	if body := decodeError(t, rec); body.Code != "NOT_FOUND" {
		t.Errorf("code = %q, want NOT_FOUND", body.Code)
	}
	if !svc.called("Versions") {
		t.Error("404 应由用例层给出（不可见 = 不存在），而不是由路由或 handler 兜底")
	}
}
