package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

type fakeAppService struct {
	app.Service
	detail         *domain.ModelDetail
	tags           []domain.Tag
	suggestTags    []domain.TagSuggestion
	createConflict bool
	patched        *app.PatchRequest
	createdTags    []domain.Tag
	previewBundle  *app.PreviewBundle
	previewRes     map[string]*app.PreviewResource
}

func (f *fakeAppService) Preview(_ context.Context, _ domain.Principal, _ domain.ModelID, _ domain.RevisionID, _ bool) (*app.PreviewBundle, error) {
	if f.previewBundle == nil {
		return nil, domain.ErrNotFound
	}
	return f.previewBundle, nil
}

func (f *fakeAppService) PreviewResource(_ context.Context, _ domain.Principal, _ domain.ModelID, _ domain.RevisionID, artifactID string, _ bool) (*app.PreviewResource, error) {
	if f.previewRes == nil || f.previewRes[artifactID] == nil {
		return nil, domain.ErrNotFound
	}
	return f.previewRes[artifactID], nil
}

func (f *fakeAppService) ModelDetail(_ context.Context, _ domain.Principal, id domain.ModelID) (*domain.ModelDetail, error) {
	if f.detail == nil || f.detail.ID != id {
		return nil, domain.ErrNotFound
	}
	return f.detail, nil
}

func (f *fakeAppService) Tags(_ context.Context, _ domain.Principal, _ *domain.TagType, _ string, _ int) ([]domain.Tag, error) {
	return f.tags, nil
}

func (f *fakeAppService) Suggest(_ context.Context, _ domain.Principal, _ string, _ []domain.TagType, _ int) ([]domain.TagSuggestion, error) {
	return f.suggestTags, nil
}

func (f *fakeAppService) CreateTag(_ context.Context, _ domain.Principal, typ domain.TagType, name string) (*domain.Tag, error) {
	if f.createConflict {
		return nil, domain.ErrConflict
	}
	t := domain.Tag{ID: domain.TagID("tag_new_" + name), Type: typ, Name: name}
	f.createdTags = append(f.createdTags, t)
	return &t, nil
}

func (f *fakeAppService) PatchModel(_ context.Context, _ domain.Principal, _ domain.ModelID, _ int64, patch app.PatchRequest) (*domain.ModelDetail, error) {
	cp := patch
	f.patched = &cp
	return f.detail, nil
}

func TestOpenAIClientAndClassifyService(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// 故意带 ```json 围栏，且混入受控 rating 标签验证硬拦截。
		content := "```json\n" +
			`{"tags":[{"id":"t_work","type":"work","name":"Vocaloid"},{"type":"character","name":"Miku"},{"type":"rating","name":"r18"}],"confidence":0.92,"reason":"filename indicates Hatsune Miku"}` +
			"\n```"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		})
	}))
	defer srv.Close()

	cfg := Config{
		BaseURL:       srv.URL,
		APIKey:        "test-key",
		Model:         "gpt-4o-mini",
		MinConfidence: 0.75,
	}
	fakeApp := &fakeAppService{
		detail: &domain.ModelDetail{
			ModelSummary: domain.ModelSummary{
				ID:          "m_1",
				DisplayName: "Miku_V2.ysm",
				RowVersion:  3,
			},
		},
		tags: []domain.Tag{
			{ID: "t_work", Type: domain.TagWork, Name: "Vocaloid", Canonical: "vocaloid"},
			{ID: "t_r18", Type: domain.TagRating, Name: "r18", Canonical: "r18"},
		},
	}
	admin := domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true}
	svc := NewService(fakeApp, cfg, nil)

	// 1. Dry-run：只返回匹配与新标签建议，不落库，且 rating 被硬拦截。
	dry, err := svc.ClassifyModel(t.Context(), admin, "m_1", Options{Apply: false})
	if err != nil {
		t.Fatalf("dry-run classify: %v", err)
	}
	if dry.Applied || dry.SkippedReason != "dry_run" {
		t.Fatalf("dry-run state unexpected: %+v", dry)
	}
	if fakeApp.patched != nil {
		t.Fatalf("dry-run 不得调用 PatchModel")
	}
	if len(dry.MatchedTags) != 1 || dry.MatchedTags[0].ID != "t_work" {
		t.Fatalf("matchedTags = %+v, want [t_work]", dry.MatchedTags)
	}
	if len(dry.SuggestedNewTags) != 1 || dry.SuggestedNewTags[0].Name != "Miku" {
		t.Fatalf("suggestedNewTags = %+v, want [Miku] (rating must be dropped)", dry.SuggestedNewTags)
	}

	// 2. Apply + AllowCreateTags：落库并创建新标签，同样绝不创建/绑定 rating。
	res, err := svc.ClassifyModel(t.Context(), admin, "m_1", Options{Apply: true, AllowCreateTags: true})
	if err != nil {
		t.Fatalf("apply classify: %v", err)
	}
	if !res.Applied || len(res.AppliedTags) != 2 {
		t.Fatalf("apply result unexpected: %+v", res)
	}
	if fakeApp.patched == nil || len(fakeApp.patched.AddTags) != 2 {
		t.Fatalf("PatchModel addTags = %+v, want 2", fakeApp.patched)
	}
	if len(fakeApp.createdTags) != 1 || fakeApp.createdTags[0].Name != "Miku" {
		t.Fatalf("createdTags = %+v, want [Miku]", fakeApp.createdTags)
	}
}

func TestClassifySkipsLowConfidence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{
					"content": `{"tags":[{"id":"t_work","type":"work","name":"Vocaloid"}],"confidence":0.40,"reason":"uncertain"}`,
				}},
			},
		})
	}))
	defer srv.Close()

	fakeApp := &fakeAppService{
		detail: &domain.ModelDetail{ModelSummary: domain.ModelSummary{ID: "m_2", DisplayName: "unknown.ysm", RowVersion: 1}},
		tags:   []domain.Tag{{ID: "t_work", Type: domain.TagWork, Name: "Vocaloid", Canonical: "vocaloid"}},
	}
	admin := domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true}
	svc := NewService(fakeApp, Config{BaseURL: srv.URL, Model: "local-llm", MinConfidence: 0.75}, nil)

	res, err := svc.ClassifyModel(t.Context(), admin, "m_2", Options{Apply: true})
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if res.Applied || fakeApp.patched != nil {
		t.Fatalf("低置信度不得自动落库: %+v", res)
	}
}

func TestConfigFromEnvFailClosed(t *testing.T) {
	t.Setenv("YSMCLOSET_AI_BASE_URL", "")
	t.Setenv("YSMCLOSET_AI_MODEL", "")
	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatal("未配置环境变量时 AI 分类器应默认关闭（fail-closed）")
	}
}

func TestExtractJSONReasoningAndProse(t *testing.T) {
	raw := "<think>先分析文件名，应该是初音未来</think>\nSure, here is the JSON:\n```json\n{\"tags\":[{\"type\":\"character\",\"name\":\"Miku\"}],\"confidence\":0.9,\"reason\":\"ok\"}\n```\nHope this helps!"
	got := extractJSON(raw)
	var out RawClassification
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("extractJSON failed to parse %q: %v", got, err)
	}
	if len(out.Tags) != 1 || out.Tags[0].Name != "Miku" {
		t.Fatalf("parsed tags = %+v, want [Miku]", out.Tags)
	}
}

func TestOpenAIClientTransientErrorsAndUTF8Truncate(t *testing.T) {
	longCN := strings.Repeat("限流错误", 120)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(longCN))
		case "Bearer bad-request":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("invalid model"))
		}
	}))
	defer srv.Close()

	c429 := NewOpenAIClient(Config{BaseURL: srv.URL, APIKey: "rate-limit", Model: "m"})
	_, err := c429.Classify(t.Context(), ClassifyPrompt{ModelID: "m_1"})
	if !errors.Is(err, ErrTransient) {
		t.Fatalf("429 should wrap ErrTransient, got: %v", err)
	}
	if !utf8.ValidString(err.Error()) {
		t.Fatalf("truncated UTF-8 error message is invalid: %q", err.Error())
	}

	c400 := NewOpenAIClient(Config{BaseURL: srv.URL, APIKey: "bad-request", Model: "m"})
	_, err = c400.Classify(t.Context(), ClassifyPrompt{ModelID: "m_1"})
	if errors.Is(err, ErrTransient) {
		t.Fatalf("400 must not wrap ErrTransient, got: %v", err)
	}
}

func TestClassifyLookupFallbackAndNaNClamp(t *testing.T) {
	if got := clampConfidence(math.NaN()); got != 0 {
		t.Fatalf("clampConfidence(NaN) = %v, want 0", got)
	}
	if got := clampConfidence(math.Inf(1)); got != 1 {
		t.Fatalf("clampConfidence(+Inf) = %v, want 1", got)
	}

	// 场景：库中已有标签 "Touhou" 不在首轮 candidateTags 里，但 Suggest 能查到；应直接复用为 MatchedTags。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{
					"content": `{"tags":[{"type":"work","name":"Touhou"}],"confidence":0.95,"reason":"ok"}`,
				}},
			},
		})
	}))
	defer srv.Close()

	fakeApp := &fakeAppService{
		detail:      &domain.ModelDetail{ModelSummary: domain.ModelSummary{ID: "m_3", DisplayName: "Reimu.ysm", RowVersion: 2}},
		tags:        nil,
		suggestTags: []domain.TagSuggestion{{TagID: "t_touhou", Type: domain.TagWork, Name: "Touhou"}},
	}
	admin := domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true}
	svc := NewService(fakeApp, Config{BaseURL: srv.URL, Model: "local", MinConfidence: 0.75}, nil)

	res, err := svc.ClassifyModel(t.Context(), admin, "m_3", Options{Apply: true, AllowCreateTags: false})
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if !res.Applied || len(res.MatchedTags) != 1 || res.MatchedTags[0].ID != "t_touhou" {
		t.Fatalf("expected Suggest fallback match t_touhou, got: %+v", res)
	}
}

func TestClassifyVisionMultimodalAndFallback(t *testing.T) {
	var seenImageParts int
	var seenTextOnly bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.Messages) == 2 {
			raw := strings.TrimSpace(string(req.Messages[1].Content))
			if strings.HasPrefix(raw, "[") {
				var parts []map[string]any
				if err := json.Unmarshal([]byte(raw), &parts); err == nil {
					for _, p := range parts {
						if p["type"] == "image_url" {
							seenImageParts++
						}
					}
				}
			} else if strings.HasPrefix(raw, "\"") {
				seenTextOnly = true
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{
					"content": `{"tags":[{"type":"character","name":"Miku"}],"confidence":0.9,"reason":"visual texture match"}`,
				}},
			},
		})
	}))
	defer srv.Close()

	tinyPNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	fakeApp := &fakeAppService{
		detail: &domain.ModelDetail{
			ModelSummary: domain.ModelSummary{ID: "m_vis", DisplayName: "miku.ysm", RowVersion: 1},
			Published:    &domain.RevisionSummary{ID: "rev_1", ModelID: "m_vis"},
		},
		previewBundle: &app.PreviewBundle{
			Resources: []domain.PreviewArtifact{
				{ID: "art_ir", Kind: "ir", MediaType: "application/json", SizeBytes: 128},
				{ID: "art_big", Kind: "texture", MediaType: "image/png", SizeBytes: 2 * 1024 * 1024},
				{ID: "art_tex1", Kind: "texture", MediaType: "image/png", SizeBytes: int64(len(tinyPNG))},
				{ID: "art_tex2", Kind: "texture", MediaType: "image/jpeg", SizeBytes: int64(len(tinyPNG))},
				{ID: "art_tex3", Kind: "texture", MediaType: "image/png", SizeBytes: int64(len(tinyPNG))},
			},
		},
		previewRes: map[string]*app.PreviewResource{
			"art_tex1": {MediaType: "image/png", Open: func() ([]byte, error) { return tinyPNG, nil }},
			"art_tex2": {MediaType: "image/jpeg", Open: func() ([]byte, error) { return tinyPNG, nil }},
			"art_tex3": {MediaType: "image/png", Open: func() ([]byte, error) { return tinyPNG, nil }},
		},
	}

	admin := domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true}
	svc := NewService(fakeApp, Config{
		BaseURL:       srv.URL,
		Model:         "gpt-4o-mini",
		Vision:        true,
		MaxImageBytes: 512 * 1024,
	}, nil)

	// 1. 开启 Vision 且有合法贴图：最多附带 2 张（自动跳过 IR、超体积贴图和第 3 张）。
	res, err := svc.ClassifyModel(t.Context(), admin, "m_vis", Options{Apply: false})
	if err != nil {
		t.Fatalf("vision classify: %v", err)
	}
	if !res.UsedVision {
		t.Fatalf("expected UsedVision=true, got %+v", res)
	}
	if seenImageParts != MaxVisionImages {
		t.Fatalf("seenImageParts = %d, want %d", seenImageParts, MaxVisionImages)
	}

	// 2. 预览不存在时优雅降级为纯文本字符串载荷，且 UsedVision=false。
	fakeApp.previewBundle = nil
	res2, err := svc.ClassifyModel(t.Context(), admin, "m_vis", Options{Apply: false})
	if err != nil {
		t.Fatalf("vision fallback classify: %v", err)
	}
	if res2.UsedVision {
		t.Fatalf("expected UsedVision=false when preview unavailable, got %+v", res2)
	}
	if !seenTextOnly {
		t.Fatalf("expected text-only string content when no preview images available")
	}
}

func TestDecodeMessageContentArrayAndString(t *testing.T) {
	gotStr, err := decodeMessageContent(json.RawMessage(`"{\"tags\":[],\"confidence\":0.8}"`))
	if err != nil || !strings.Contains(gotStr, "0.8") {
		t.Fatalf("string content decode failed: %q, %v", gotStr, err)
	}
	gotArr, err := decodeMessageContent(json.RawMessage(`[{"type":"text","text":"{\"tags\":[]"},{"type":"text","text":",\"confidence\":0.9}"}]`))
	if err != nil || !strings.Contains(gotArr, "0.9") {
		t.Fatalf("array content decode failed: %q, %v", gotArr, err)
	}
}
