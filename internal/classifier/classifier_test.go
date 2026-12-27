package classifier

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

type fakeAppService struct {
	app.Service
	detail      *domain.ModelDetail
	tags        []domain.Tag
	patched     *app.PatchRequest
	createdTags []domain.Tag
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

func (f *fakeAppService) CreateTag(_ context.Context, _ domain.Principal, typ domain.TagType, name string) (*domain.Tag, error) {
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
	t.Setenv("YMM_AI_BASE_URL", "")
	t.Setenv("YMM_AI_MODEL", "")
	cfg := ConfigFromEnv()
	if cfg.Enabled() {
		t.Fatal("未配置环境变量时 AI 分类器应默认关闭（fail-closed）")
	}
}
