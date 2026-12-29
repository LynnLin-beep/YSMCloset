package main

import (
	"context"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

type pagedFakeApp struct {
	app.Service
	pages map[string]*app.SearchResult
}

func (f *pagedFakeApp) Search(_ context.Context, _ domain.Principal, req app.SearchRequest) (*app.SearchResult, error) {
	if res, ok := f.pages[req.Cursor]; ok {
		return res, nil
	}
	return &app.SearchResult{}, nil
}

func TestCollectClassifyTargetsPaginatesUntagged(t *testing.T) {
	fake := &pagedFakeApp{
		pages: map[string]*app.SearchResult{
			"": {
				SearchResult: domain.SearchResult{
					Items: []domain.ModelSummary{
						{ID: "m_1", Tags: []domain.Tag{{ID: "t1", Type: domain.TagWork, Name: "Vocaloid"}}},
						{ID: "m_2", Tags: []domain.Tag{{ID: "t2", Type: domain.TagAuthor, Name: "Alice"}}},
					},
					NextCursor: "page2",
				},
			},
			"page2": {
				SearchResult: domain.SearchResult{
					Items: []domain.ModelSummary{
						{ID: "m_3", Tags: []domain.Tag{{ID: "tr", Type: domain.TagRating, Name: "all-ages"}}},
						{ID: "m_4", Tags: nil},
					},
					NextCursor: "",
				},
			},
		},
	}

	got, err := collectClassifyTargets(t.Context(), fake, domain.Principal{Role: domain.RoleAdmin}, "", true, 2)
	if err != nil {
		t.Fatalf("collectClassifyTargets: %v", err)
	}
	if len(got) != 2 || got[0] != "m_3" || got[1] != "m_4" {
		t.Fatalf("targets = %v, want [m_3 m_4]", got)
	}
}
