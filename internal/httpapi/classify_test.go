package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

type stubProvider struct {
	res *classifier.RawClassification
	err error
}

func (p stubProvider) Classify(_ context.Context, _ classifier.ClassifyPrompt) (*classifier.RawClassification, error) {
	return p.res, p.err
}

func withSessionAndCSRF(req *http.Request, token string) *http.Request {
	req.AddCookie(&http.Cookie{Name: "ysmcloset_session", Value: token})
	req.AddCookie(&http.Cookie{Name: "ysmcloset_csrf", Value: "csrf-tok"})
	req.Header.Set("X-CSRF-Token", "csrf-tok")
	return req
}

func TestClassifyEndpoint(t *testing.T) {
	editor := &domain.Principal{UserID: "u-ed", Role: domain.RoleEditor, Active: true}
	viewer := &domain.Principal{UserID: "u-vw", Role: domain.RoleViewer, Active: true}

	svc := &fakeService{
		principalFn: func(_ context.Context, tok string) (*domain.Principal, error) {
			switch tok {
			case "tok-editor":
				return editor, nil
			case "tok-viewer":
				return viewer, nil
			default:
				return nil, domain.ErrUnauthorized
			}
		},
		detailFn: func(_ context.Context, _ domain.Principal, id domain.ModelID) (*domain.ModelDetail, error) {
			if id != "mdl-1" {
				return nil, domain.ErrNotFound
			}
			return &domain.ModelDetail{
				ModelSummary: domain.ModelSummary{ID: "mdl-1", DisplayName: "Miku.ysm", RowVersion: 4},
			}, nil
		},
		suggestFn: func(_ context.Context, _ domain.Principal, _ string, _ []domain.TagType) ([]domain.TagSuggestion, error) {
			return []domain.TagSuggestion{
				{TagID: "t-work", Type: domain.TagWork, Name: "Vocaloid"},
			}, nil
		},
	}

	// 1. 未配置 Classifier 时返回 503 AI_NOT_CONFIGURED。
	hNoAI := httpapi.New(svc, httpapi.Config{})
	req := withSessionAndCSRF(httptest.NewRequest(http.MethodPost, "http://example.test/api/v1/models/mdl-1/classify", nil), "tok-editor")
	rec := httptest.NewRecorder()
	hNoAI.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "AI_NOT_CONFIGURED") {
		t.Fatalf("expected AI_NOT_CONFIGURED, got %s", rec.Body.String())
	}

	// 2. 配置 Classifier 后：viewer 被 403 拒绝。
	aiSvc := classifier.NewService(svc, classifier.Config{MinConfidence: 0.75}, stubProvider{
		res: &classifier.RawClassification{
			Tags: []classifier.TagRef{
				{ID: "t-work", Type: domain.TagWork, Name: "Vocaloid"},
				{Type: domain.TagCharacter, Name: "Miku"},
			},
			Confidence: 0.91,
			Reason:     "matched filename",
		},
	})
	h := httpapi.New(svc, httpapi.Config{Classifier: aiSvc})

	reqViewer := withSessionAndCSRF(httptest.NewRequest(http.MethodPost, "http://example.test/api/v1/models/mdl-1/classify", nil), "tok-viewer")
	recViewer := httptest.NewRecorder()
	h.ServeHTTP(recViewer, reqViewer)
	if recViewer.Code != http.StatusForbidden {
		t.Fatalf("viewer status = %d, want 403; body=%s", recViewer.Code, recViewer.Body.String())
	}

	// 3. editor 发起 dry-run 分类（空请求体）：200 返回建议。
	reqOK := withSessionAndCSRF(httptest.NewRequest(http.MethodPost, "http://example.test/api/v1/models/mdl-1/classify", nil), "tok-editor")
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("editor classify status = %d, want 200; body=%s", recOK.Code, recOK.Body.String())
	}
	var got classifier.Result
	if err := json.Unmarshal(recOK.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.ModelID != "mdl-1" || got.Applied || len(got.MatchedTags) != 1 || len(got.SuggestedNewTags) != 1 {
		t.Fatalf("unexpected classify result: %+v", got)
	}

	// 4. 非法 minConfidence 返回 422。
	reqBad := withSessionAndCSRF(httptest.NewRequest(http.MethodPost, "http://example.test/api/v1/models/mdl-1/classify", strings.NewReader(`{"minConfidence":1.5}`)), "tok-editor")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad minConfidence status = %d, want 422; body=%s", recBad.Code, recBad.Body.String())
	}

	// 5. 缺少 CSRF 头被拒绝（403）。
	reqNoCSRF := httptest.NewRequest(http.MethodPost, "http://example.test/api/v1/models/mdl-1/classify", nil)
	reqNoCSRF.AddCookie(&http.Cookie{Name: "ysmcloset_session", Value: "tok-editor"})
	recNoCSRF := httptest.NewRecorder()
	h.ServeHTTP(recNoCSRF, reqNoCSRF)
	if recNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d, want 403", recNoCSRF.Code)
	}
}
