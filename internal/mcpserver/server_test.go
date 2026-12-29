package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

type fakeService struct {
	app.Service
	detail  *domain.ModelDetail
	patched *app.PatchRequest
}

func (f *fakeService) Search(_ context.Context, _ domain.Principal, _ app.SearchRequest) (*app.SearchResult, error) {
	return &app.SearchResult{
		SearchResult: domain.SearchResult{
			Items: []domain.ModelSummary{
				{ID: "m_1", DisplayName: "TaggedModel", Tags: []domain.Tag{{ID: "t_1", Type: domain.TagWork, Name: "Vocaloid"}}},
				{ID: "m_2", DisplayName: "UntaggedModel", Tags: []domain.Tag{{ID: "t_r", Type: domain.TagRating, Name: "all-ages"}}},
			},
			TotalEstimate: 2,
		},
	}, nil
}

func (f *fakeService) ModelDetail(_ context.Context, _ domain.Principal, id domain.ModelID) (*domain.ModelDetail, error) {
	if f.detail != nil && f.detail.ID == id {
		return f.detail, nil
	}
	return nil, domain.ErrNotFound
}

func (f *fakeService) Tags(_ context.Context, _ domain.Principal, _ *domain.TagType, _ string, _ int) ([]domain.Tag, error) {
	return []domain.Tag{
		{ID: "t_1", Type: domain.TagWork, Name: "Vocaloid"},
		{ID: "t_r", Type: domain.TagRating, Name: "r18"},
	}, nil
}

func (f *fakeService) PatchModel(_ context.Context, _ domain.Principal, _ domain.ModelID, _ int64, patch app.PatchRequest) (*domain.ModelDetail, error) {
	cp := patch
	f.patched = &cp
	return f.detail, nil
}

func TestMCPStdioLifecycleAndTools(t *testing.T) {
	svc := &fakeService{
		detail: &domain.ModelDetail{
			ModelSummary: domain.ModelSummary{
				ID:          "m_2",
				DisplayName: "UntaggedModel",
				RowVersion:  4,
			},
		},
	}
	srv := &Server{
		App:       svc,
		Principal: domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true},
		Version:   "test",
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_models","arguments":{"untaggedOnly":true}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_tag","arguments":{"type":"rating","name":"r18"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"apply_model_tags","arguments":{"modelId":"m_2","addTags":["t_1"],"dryRun":false}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(t.Context(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 5 条带 id 的请求 + 1 条 notification（不回包） ⇒ 恰好 5 行响应。
	if len(lines) != 5 {
		t.Fatalf("responses = %d, want 5:\n%s", len(lines), out.String())
	}

	// id=1: initialize
	var r1 rpcResponse
	if err := json.Unmarshal([]byte(lines[0]), &r1); err != nil || r1.Error != nil {
		t.Fatalf("initialize failed: %s", lines[0])
	}

	// id=2: tools/list
	if !strings.Contains(lines[1], `"classify_model"`) || !strings.Contains(lines[1], `"apply_model_tags"`) {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}

	// id=3: untaggedOnly=true 应只保留 m_2（只有 rating 标签仍视为未分类）
	if !strings.Contains(lines[2], "UntaggedModel") || strings.Contains(lines[2], "TaggedModel") {
		t.Fatalf("untaggedOnly filter failed: %s", lines[2])
	}

	// id=4: create_tag(rating) 必须被拒绝
	if !strings.Contains(lines[3], `"isError":true`) || !strings.Contains(lines[3], "forbidden") {
		t.Fatalf("create_tag(rating) must fail: %s", lines[3])
	}

	// id=5: apply_model_tags 正常落库
	if svc.patched == nil || len(svc.patched.AddTags) != 1 || svc.patched.AddTags[0] != "t_1" {
		t.Fatalf("apply_model_tags did not patch model: %+v", svc.patched)
	}
}

func TestMCPListTagsFiltersRatingAndParseErrorHasNullID(t *testing.T) {
	svc := &fakeService{}
	srv := &Server{
		App:       svc,
		Principal: domain.Principal{UserID: "u_admin", Role: domain.RoleAdmin, Active: true},
		Version:   "test",
	}

	input := strings.Join([]string{
		`{not-valid-json`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"list_tags","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"list_tags","arguments":{"type":"rating"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(t.Context(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("responses = %d, want 3:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"id":null`) || !strings.Contains(lines[0], `-32700`) {
		t.Fatalf("parse error must include id:null and -32700: %s", lines[0])
	}
	if strings.Contains(lines[1], "r18") || !strings.Contains(lines[1], "Vocaloid") {
		t.Fatalf("list_tags must filter out rating tags: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"isError":true`) || !strings.Contains(lines[2], "forbidden") {
		t.Fatalf("list_tags(type=rating) must be rejected: %s", lines[2])
	}
}
