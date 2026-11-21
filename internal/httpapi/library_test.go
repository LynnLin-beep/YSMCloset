package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/httpapi"
)

func TestSearchParsesFiltersAndLimit(t *testing.T) {
	var got app.SearchRequest
	var gotPrincipal domain.Principal
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.searchFn = func(_ context.Context, p domain.Principal, req app.SearchRequest) (*app.SearchResult, error) {
		got, gotPrincipal = req, p
		res := &app.SearchResult{AppliedLimit: req.Limit}
		res.Items = []domain.ModelSummary{}
		res.PolicyEpoch = p.PolicyEpoch
		return res, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet,
		"/api/v1/models?q=%E5%B0%8F%E7%8B%90&author=t1&author=t2&work=t3&character=t4&rating=t5&tag=t6,t7&limit=5&cursor=abc",
		"", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if got.Query != "小狐" {
		t.Errorf("q = %q", got.Query)
	}
	if strings.Join(idsToStrings(got.Filters.Author), ",") != "t1,t2" {
		t.Errorf("author = %v", got.Filters.Author)
	}
	if strings.Join(idsToStrings(got.Filters.Custom), ",") != "t6,t7" {
		t.Errorf("tag 应支持逗号分隔: %v", got.Filters.Custom)
	}
	if got.Limit != 5 || got.Cursor != "abc" {
		t.Errorf("limit=%d cursor=%q", got.Limit, got.Cursor)
	}
	if gotPrincipal.UserID != "u-admin" {
		t.Errorf("principal 未透传: %+v", gotPrincipal)
	}

	// 契约要求数组字段永远不是 null。
	var page struct {
		Items  []json.RawMessage `json:"items"`
		Facets struct {
			Author    []json.RawMessage `json:"author"`
			Work      []json.RawMessage `json:"work"`
			Character []json.RawMessage `json:"character"`
			Rating    []json.RawMessage `json:"rating"`
			Custom    []json.RawMessage `json:"custom"`
		} `json:"facets"`
		PolicyEpoch int64 `json:"policyEpoch"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if page.Items == nil || page.Facets.Author == nil || page.Facets.Custom == nil {
		t.Fatalf("数组字段不能是 null: %s", rec.Body.String())
	}
	if page.PolicyEpoch != 3 {
		t.Errorf("policyEpoch = %d", page.PolicyEpoch)
	}
}

func idsToStrings(ids []domain.TagID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

func TestSearchDefaultLimitAndBounds(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	var gotLimit int
	svc.searchFn = func(_ context.Context, _ domain.Principal, req app.SearchRequest) (*app.SearchResult, error) {
		gotLimit = req.Limit
		res := &app.SearchResult{AppliedLimit: req.Limit}
		res.Items = []domain.ModelSummary{}
		return res, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	if rec := serve(h, http.MethodGet, "/api/v1/models", "", sessionCookie("s")); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if gotLimit != 24 {
		t.Errorf("默认 limit = %d, want 24", gotLimit)
	}

	for _, q := range []string{"?limit=0", "?limit=101", "?limit=abc", "?limit=-1"} {
		rec := serve(h, http.MethodGet, "/api/v1/models"+q, "", sessionCookie("s"))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s status = %d, want 422", q, rec.Code)
		}
	}

	long := strings.Repeat("あ", 201)
	rec := serve(h, http.MethodGet, "/api/v1/models?q="+long, "", sessionCookie("s"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("超长 q status = %d, want 422", rec.Code)
	}
}

func TestModelDetailEmitsETag(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.detailFn = func(context.Context, domain.Principal, domain.ModelID) (*domain.ModelDetail, error) {
		return okDetail("m1", 7), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/models/m1", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if etag := rec.Header().Get("ETag"); etag != `"m-m1-7"` {
		t.Fatalf("ETag = %q, want %q", etag, `"m-m1-7"`)
	}
	var detail struct {
		ID           string `json:"id"`
		DisplayName  string `json:"displayName"`
		SourceID     string `json:"sourceId"`
		SourceStatus string `json:"sourceStatus"`
		Tags         []any  `json:"tags"`
		Capability   struct {
			Indexed string `json:"indexed"`
			Static  string `json:"static"`
			Wheel   string `json:"wheel"`
		} `json:"capability"`
		RowVersion int64 `json:"rowVersion"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if detail.ID != "m1" || detail.DisplayName != "小狐" || detail.SourceID != "s1" || detail.RowVersion != 7 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if detail.Tags == nil {
		t.Fatal("tags 不能是 null")
	}
}

func TestPatchModelUsesIfMatchVersion(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	var gotVersion int64
	var gotPatch app.PatchRequest
	svc.patchModelFn = func(_ context.Context, _ domain.Principal, id domain.ModelID, expected int64, patch app.PatchRequest) (*domain.ModelDetail, error) {
		if id != "m1" {
			t.Errorf("id = %q", id)
		}
		gotVersion, gotPatch = expected, patch
		return okDetail("m1", expected+1), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	opts := append(authed(), header("If-Match", `"m-m1-7"`))
	rec := serve(h, http.MethodPatch, "/api/v1/models/m1",
		`{"displayName":"新名字","addTags":["t1"],"removeTags":["t2"]}`, opts...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotVersion != 7 {
		t.Errorf("expectedRowVersion = %d, want 7", gotVersion)
	}
	if gotPatch.DisplayName == nil || *gotPatch.DisplayName != "新名字" {
		t.Errorf("displayName = %v", gotPatch.DisplayName)
	}
	if len(gotPatch.AddTags) != 1 || gotPatch.AddTags[0] != "t1" {
		t.Errorf("addTags = %v", gotPatch.AddTags)
	}
	if etag := rec.Header().Get("ETag"); etag != `"m-m1-8"` {
		t.Errorf("更新后 ETag = %q, want %q", etag, `"m-m1-8"`)
	}
}

func TestPatchModelRequiresValidIfMatch(t *testing.T) {
	cases := []string{"", `"m-m1"`, `m-m1-7`, `W/"m-m1-7"`, `"m-other-7"`, `"m-m1-x"`}
	for _, ifMatch := range cases {
		t.Run("ifmatch="+ifMatch, func(t *testing.T) {
			svc := &fakeService{}
			svc.principalFn = allowPrincipal(testAdmin())
			svc.patchModelFn = func(context.Context, domain.Principal, domain.ModelID, int64, app.PatchRequest) (*domain.ModelDetail, error) {
				return okDetail("m1", 8), nil
			}
			h := httpapi.New(svc, httpapi.Config{})
			opts := authed()
			if ifMatch != "" {
				opts = append(opts, header("If-Match", ifMatch))
			}
			rec := serve(h, http.MethodPatch, "/api/v1/models/m1", `{"displayName":"x"}`, opts...)
			if rec.Code != http.StatusPreconditionFailed {
				t.Fatalf("status = %d, want 412 (body=%s)", rec.Code, rec.Body.String())
			}
			if svc.called("PatchModel") {
				t.Error("If-Match 不合法时不应触达用例层")
			}
		})
	}
}

func TestPatchModelRejectsUnknownFieldsAndBadDisplayName(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.patchModelFn = func(context.Context, domain.Principal, domain.ModelID, int64, app.PatchRequest) (*domain.ModelDetail, error) {
		return okDetail("m1", 8), nil
	}
	h := httpapi.New(svc, httpapi.Config{})
	for _, body := range []string{
		`{"displayName":""}`,
		`{"displayName":"` + strings.Repeat("a", 201) + `"}`,
		`{"displayName":"ok","state":"published"}`,
		`[]`,
	} {
		opts := append(authed(), header("If-Match", `"m-m1-7"`))
		rec := serve(h, http.MethodPatch, "/api/v1/models/m1", body, opts...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%q status = %d, want 422 (resp=%s)", body, rec.Code, rec.Body.String())
		}
	}
}

func TestBulkTagLimits(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	var gotItems int
	svc.bulkTagFn = func(_ context.Context, _ domain.Principal, req app.BulkTagRequest) (*app.BulkTagResult, error) {
		gotItems = len(req.Items)
		return &app.BulkTagResult{Updated: []app.BulkTagOutcome{{ModelID: "m1", RowVersion: 2}}}, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodPost, "/api/v1/models/bulk-tag",
		`{"items":[{"modelId":"m1","expectedRowVersion":1}],"addTags":["t1"]}`, authed()...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotItems != 1 {
		t.Errorf("items = %d, want 1", gotItems)
	}
	var res struct {
		Updated []struct {
			ModelID    string `json:"modelId"`
			RowVersion int64  `json:"rowVersion"`
		} `json:"updated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if len(res.Updated) != 1 || res.Updated[0].ModelID != "m1" || res.Updated[0].RowVersion != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}

	// 上限 100：101 条直接 422，且不触达用例层。
	items := make([]string, 101)
	for i := range items {
		items[i] = `{"modelId":"m` + string(rune('a'+i%26)) + `","expectedRowVersion":1}`
	}
	tooMany := `{"items":[` + strings.Join(items, ",") + `]}`
	svc.calls = nil
	if rec := serve(h, http.MethodPost, "/api/v1/models/bulk-tag", tooMany, authed()...); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("101 条 status = %d, want 422", rec.Code)
	}
	if svc.called("BulkTag") {
		t.Error("超上限批次不应触达用例层")
	}

	for _, body := range []string{`{}`, `{"items":[]}`, `{"items":[{"modelId":"","expectedRowVersion":1}]}`} {
		if rec := serve(h, http.MethodPost, "/api/v1/models/bulk-tag", body, authed()...); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s status = %d, want 422", body, rec.Code)
		}
	}
}

func TestPreviewAndResource(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.previewFn = func(_ context.Context, _ domain.Principal, id domain.ModelID, rev domain.RevisionID, adminRoute bool) (*app.PreviewBundle, error) {
		if id != "m1" || rev != "r1" || adminRoute {
			t.Errorf("unexpected preview args id=%q rev=%q admin=%v", id, rev, adminRoute)
		}
		return &app.PreviewBundle{IR: []byte(`{"schema":"ymm.preview/1"}`)}, nil
	}
	svc.resourceFn = func(_ context.Context, _ domain.Principal, id domain.ModelID, rev domain.RevisionID, artifactID string, adminRoute bool) (*app.PreviewResource, error) {
		switch artifactID {
		case "ok":
			return &app.PreviewResource{MediaType: "image/png", Digest: "d", Open: func() ([]byte, error) {
				return []byte("PNGDATA"), nil
			}}, nil
		case "svg":
			return &app.PreviewResource{MediaType: "image/svg+xml", Digest: "d", Open: func() ([]byte, error) {
				return []byte("<svg/>"), nil
			}}, nil
		}
		return nil, domain.ErrNotFound
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/models/m1/revisions/r1/preview", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.ymm.preview-ir+json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "ymm.preview/1") {
		t.Errorf("body = %s", rec.Body.String())
	}
	if v := rec.Header().Get("X-Content-Type-Options"); v != "nosniff" {
		t.Errorf("nosniff = %q", v)
	}

	bin := serve(h, http.MethodGet, "/api/v1/models/m1/revisions/r1/resources/ok", "", sessionCookie("s"))
	if bin.Code != http.StatusOK {
		t.Fatalf("resource status = %d", bin.Code)
	}
	if ct := bin.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("resource Content-Type = %q, want image/png", ct)
	}
	if v := bin.Header().Get("X-Content-Type-Options"); v != "nosniff" {
		t.Errorf("resource 缺少 nosniff")
	}
	if cc := bin.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("resource Cache-Control = %q", cc)
	}
	if bin.Body.String() != "PNGDATA" {
		t.Errorf("body = %q", bin.Body.String())
	}

	// 非白名单类型不得下发（按不可见 404 处理，避免泄漏资源存在性）。
	bad := serve(h, http.MethodGet, "/api/v1/models/m1/revisions/r1/resources/svg", "", sessionCookie("s"))
	if bad.Code != http.StatusNotFound {
		t.Fatalf("svg status = %d, want 404", bad.Code)
	}
	if ct := bad.Header().Get("Content-Type"); strings.Contains(ct, "svg") {
		t.Fatalf("泄漏了非白名单类型: %q", ct)
	}

	// 未登记资源 404。
	if rec := serve(h, http.MethodGet, "/api/v1/models/m1/revisions/r1/resources/none", "", sessionCookie("s")); rec.Code != http.StatusNotFound {
		t.Fatalf("missing resource status = %d", rec.Code)
	}
}

func TestPreviewUnavailableIs404(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.previewFn = func(context.Context, domain.Principal, domain.ModelID, domain.RevisionID, bool) (*app.PreviewBundle, error) {
		return nil, domain.ErrNotFound
	}
	h := httpapi.New(svc, httpapi.Config{})
	rec := serve(h, http.MethodGet, "/api/v1/models/m1/revisions/r1/preview", "", sessionCookie("s"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(strings.ToLower(rec.Body.String()), "preview") {
		t.Errorf("404 body 泄漏预览状态: %s", rec.Body.String())
	}
}

func TestSuggestValidatesPrefixAndTypes(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	var gotPrefix string
	var gotTypes []domain.TagType
	svc.suggestFn = func(_ context.Context, _ domain.Principal, prefix string, types []domain.TagType) ([]domain.TagSuggestion, error) {
		gotPrefix, gotTypes = prefix, types
		return []domain.TagSuggestion{{TagID: "t1", Type: domain.TagAuthor, Name: "小狐", Count: 2}}, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/tags/suggest?prefix=%E5%B0%8F&types=author&types=custom&limit=5", "", sessionCookie("s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPrefix != "小" || len(gotTypes) != 2 {
		t.Errorf("prefix=%q types=%v", gotPrefix, gotTypes)
	}

	if rec := serve(h, http.MethodGet, "/api/v1/tags/suggest", "", sessionCookie("s")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("缺 prefix status = %d, want 422", rec.Code)
	}
	if rec := serve(h, http.MethodGet, "/api/v1/tags/suggest?prefix=x&types=bogus", "", sessionCookie("s")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("非法 types status = %d, want 422", rec.Code)
	}
	if rec := serve(h, http.MethodGet, "/api/v1/tags/suggest?prefix=x&limit=51", "", sessionCookie("s")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("limit 越界 status = %d, want 422", rec.Code)
	}
}

// TestSearchGroupedFalseSetsUngrouped 钉住 `grouped` 查询参数到 app.SearchRequest.Ungrouped 的翻译。
//
// 语义是**反向**的：`grouped` 默认 true（按组收敛），`grouped=false` 才逐版本返回，
// 对应 Ungrouped=true。零值必须是收敛——否则任何忘记赋值的构造点都会静默退化成
// 逐版本（fail-open），列表条数与分面全变。
func TestSearchGroupedFalseSetsUngrouped(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"", false},              // 默认：收敛
		{"?grouped=true", false}, // 显式收敛
		{"?grouped=false", true}, // 逐版本
		{"?grouped=0", true},     // 布尔字面量同样接受
		{"?grouped=false&limit=5", true},
	}
	for _, tc := range cases {
		t.Run("q="+tc.query, func(t *testing.T) {
			var got bool
			svc := &fakeService{}
			svc.principalFn = allowPrincipal(testAdmin())
			svc.searchFn = func(_ context.Context, _ domain.Principal, req app.SearchRequest) (*app.SearchResult, error) {
				got = req.Ungrouped
				res := &app.SearchResult{AppliedLimit: req.Limit}
				res.Items = []domain.ModelSummary{}
				return res, nil
			}
			h := httpapi.New(svc, httpapi.Config{})
			rec := serve(h, http.MethodGet, "/api/v1/models"+tc.query, "", sessionCookie("s"))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			if got != tc.want {
				t.Fatalf("Ungrouped = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSearchGroupedRejectsNonBoolean 断言非法 grouped 值是 422 而不是静默当成 true。
//
// 静默回落会让"我以为是逐版本"的脚本拿到收敛结果（或反之），
// 而条数语义变化正是本次发布里最容易被误读的一处。
func TestSearchGroupedRejectsNonBoolean(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.searchFn = func(context.Context, domain.Principal, app.SearchRequest) (*app.SearchResult, error) {
		t.Error("非法 grouped 不应触达用例层")
		return nil, nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	rec := serve(h, http.MethodGet, "/api/v1/models?grouped=maybe", "", sessionCookie("s"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
	body := decodeError(t, rec)
	if body.Code != "VALIDATION_FAILED" || len(body.Details) != 1 || body.Details[0].Field != "grouped" {
		t.Fatalf("body = %+v, want VALIDATION_FAILED/grouped", body)
	}
}

// TestPatchModelPassesNotes 断言 `notes` 三态透传：给值 → 指针非空；不给 → nil（不改动）。
//
// 长度上限（>1000 → 422）由用例层校验（T6）：SQLite 是 TEXT、MariaDB 是 VARCHAR(1000)，
// 两边越界行为不同，只能有一处判定。
func TestPatchModelPassesNotes(t *testing.T) {
	var gotPatch app.PatchRequest
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.patchModelFn = func(_ context.Context, _ domain.Principal, _ domain.ModelID, expected int64, patch app.PatchRequest) (*domain.ModelDetail, error) {
		gotPatch = patch
		return okDetail("m1", expected+1), nil
	}
	h := httpapi.New(svc, httpapi.Config{})

	opts := append(authed(), header("If-Match", `"m-m1-7"`))
	rec := serve(h, http.MethodPatch, "/api/v1/models/m1", `{"notes":"需要 YSM 2.5+"}`, opts...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPatch.Notes == nil || *gotPatch.Notes != "需要 YSM 2.5+" {
		t.Fatalf("notes = %v", gotPatch.Notes)
	}

	// 空串是"清空"，同样是显式意图（与 nil = 不改动区分）。
	rec = serve(h, http.MethodPatch, "/api/v1/models/m1", `{"notes":""}`, opts...)
	if rec.Code != http.StatusOK {
		t.Fatalf("清空 status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if gotPatch.Notes == nil || *gotPatch.Notes != "" {
		t.Fatalf("清空时 notes = %v, want 指向空串", gotPatch.Notes)
	}
}
