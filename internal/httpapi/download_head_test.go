package httpapi_test

// 下载端点的 HEAD 语义（405 + Allow: GET）需要完整的 handler 栈与假件，
// 因此放在外部测试包；同包内的 download_test.go 只测纯函数（头文案）。

import (
	"context"
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestPackageHeadIsRejected 断言 HEAD 不再走打包路径。
//
// 事故形状：Go 1.22+ 的 "GET" 模式同时匹配 HEAD，于是 HEAD 会**完整打包**（大目录 =
// 数十秒 CPU + 一份临时 zip，随后响应体被丢弃），而且旧实现刻意跳过
// model.package_download 审计。两者合起来 = 任何人可以零痕迹地反复消耗资源。
// 现在 HEAD 直接 405 + Allow: GET，用例层根本不会被调用。
func TestPackageHeadIsRejected(t *testing.T) {
	svc := &fakeService{}
	svc.openPackageFn = func(context.Context, domain.Principal, domain.ModelID) (*domain.PackageStream, error) {
		t.Fatal("HEAD 不得调用 OpenPackage（那会完整打包）")
		return nil, nil
	}
	h := adminHandler(t, svc)

	rec := serve(h, http.MethodHead, "/api/v1/models/mdl-1/package", "", authed()...)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("HEAD status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
		t.Fatalf("Allow = %q, want GET（告诉客户端这是取件口，不是探活口）", allow)
	}
	for _, call := range svc.calls {
		if call == "OpenPackage" {
			t.Fatalf("HEAD 触发了打包：%v", svc.calls)
		}
	}
}
