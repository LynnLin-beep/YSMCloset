package mariadb

import (
	"context"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件用**真实 MariaDB 适配器**跑一条用例层的路径：POST /admin/roots 的返回体
// 必须与随后读库（GET /admin/roots）一致。这个 bug 只会在"用例层构造的 struct"与
// "DDL 默认值"两个来源之间出现，用假仓储测不出来（假仓储会把两者写成同一个值）。
//
// 下面四个桩只为满足 app.New 的必需依赖，本用例不会走到它们。

type flowClock struct{ now time.Time }

func (c flowClock) Now() time.Time { return c.now }

type flowAuth struct{}

func (flowAuth) Authenticate(context.Context, string, string) (*app.LoginResult, error) {
	return nil, domain.ErrNotFound
}
func (flowAuth) Principal(context.Context, string) (*domain.Principal, error) {
	return nil, domain.ErrNotFound
}
func (flowAuth) Logout(context.Context, string) error { return nil }

type flowAuthorizer struct{}

func (flowAuthorizer) Resolve(context.Context, app.Tx, domain.Principal) (domain.VisibilityFilter, error) {
	return domain.VisibilityFilter{}, nil
}
func (flowAuthorizer) Visible(context.Context, app.Tx, domain.Principal, *domain.Model) (bool, error) {
	return true, nil
}
func (flowAuthorizer) Editable(context.Context, app.Tx, domain.Principal, *domain.Model) (bool, error) {
	return true, nil
}
func (flowAuthorizer) VisibleForReview(context.Context, app.Tx, domain.Principal, *domain.Model) (bool, error) {
	return true, nil
}

type flowCatalog struct{}

func (flowCatalog) Patch(context.Context, app.Tx, domain.Principal, domain.ModelID, int64, domain.MetadataPatch) (*domain.Model, error) {
	return nil, domain.ErrUnsupported
}
func (flowCatalog) Review(context.Context, app.Tx, domain.Principal, domain.RevisionID, int64, app.ReviewDecision) error {
	return domain.ErrUnsupported
}
func (flowCatalog) BulkTag(context.Context, app.Tx, domain.Principal, app.BulkTagRequest) (*app.BulkTagResult, error) {
	return nil, domain.ErrUnsupported
}

type flowPlanner struct{}

// Parse 的变参 opts 必须与 app.QueryPlanner（= internal/search.Parse）一致：
// 桩内忽略选项——本用例只跑 CreateRoot，不会解析检索请求。
func (flowPlanner) Parse(string, domain.Filters, int, ...domain.SearchOption) (domain.SearchSpec, error) {
	return domain.SearchSpec{}, domain.ErrUnsupported
}
func (flowPlanner) Encode(domain.CursorPosition) string { return "" }
func (flowPlanner) Decode(string) (domain.CursorPosition, error) {
	return domain.CursorPosition{}, domain.ErrUnsupported
}
func (flowPlanner) Validate(domain.CursorPosition, string, domain.Principal, int64, int64) error {
	return domain.ErrUnsupported
}
func (flowPlanner) FilterHash(domain.Filters, string) string { return "" }

// TestCreateRootReturnsPersistedDownloadEnabled 钉住 I1：CreateRoot 的返回体必须与
// 随后读库的结果逐字段一致。适配器的 Create **有意不写** download_enabled（取 DDL 默认 1），
// 所以用例层必须自己置 true，否则 201 响应说 false、GET 说 true。
//
// 自检：把 app/admin.go 里的 `DownloadEnabled: true` 删掉，本用例在"返回体 != 读库"处红。
func TestCreateRootReturnsPersistedDownloadEnabled(t *testing.T) {
	db := openTestDB(t)
	clock := flowClock{now: time.Date(2026, 11, 21, 12, 0, 0, 123_000_000, time.UTC)}

	a, err := app.New(app.Deps{
		Store:      db,
		Clock:      clock,
		Auth:       flowAuth{},
		Authorizer: flowAuthorizer{},
		Catalog:    flowCatalog{},
		Planner:    flowPlanner{},
		Hasher:     flowHasher{},
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}

	ctx := context.Background()
	admin := domain.Principal{UserID: "u-admin", Username: "admin", Role: domain.RoleAdmin, Active: true}

	created, err := a.CreateRoot(ctx, admin, "/library", "library", false)
	if err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}
	// 返回体必须与列默认一致（不额外限制；真正的总开关是全局配置，默认关）。
	if !created.DownloadEnabled {
		t.Fatal("CreateRoot returned downloadEnabled=false, want true (matches the DDL default)")
	}

	roots, err := a.Roots(ctx, admin)
	if err != nil {
		t.Fatalf("Roots: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("roots = %d, want 1", len(roots))
	}
	// 逐字段一致：POST 的返回体就是随后 GET 会看到的那一行。
	if roots[0] != *created {
		t.Fatalf("POST body %+v != GET %+v", *created, roots[0])
	}
}

type flowHasher struct{}

func (flowHasher) Hash(string) (string, error)         { return "", domain.ErrUnsupported }
func (flowHasher) Verify(string, string) (bool, error) { return false, domain.ErrUnsupported }
