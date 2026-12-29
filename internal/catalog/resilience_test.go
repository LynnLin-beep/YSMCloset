package catalog_test

import (
	"context"
	"errors"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/catalog"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

var boom = errors.New("boom")

// TestPatchPropagatesVisibilityError 可见性判定失败必须上抛，绝不当作「可见」或「不存在」。
func TestPatchPropagatesVisibilityError(t *testing.T) {
	f := newFixture(t, true)
	f.vis.err = boom
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("改名"),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom（不得 fail-open）", err)
	}
	assertNoWrites(t, f)
}

// TestDefaultVisibilityPropagatesRepositoryErrors 兜底判定在仓储读失败时报错，
// 而不是静默放行或静默拒绝。
func TestDefaultVisibilityPropagatesRepositoryErrors(t *testing.T) {
	cases := map[string]func(f *fixture){
		"sources_get":    func(f *fixture) { f.tx.sources.getErr = boom },
		"tags_for_model": func(f *fixture) { f.tx.models.tagsErr = boom },
		"policies_all": func(f *fixture) {
			f.tx.models.tags[modelID] = []domain.Tag{{ID: tagSecret, Type: domain.TagCustom}}
			f.tx.policies.allErr = boom
		},
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			inject(f)
			m, err := f.tx.models.Get(context.Background(), modelID)
			if err != nil {
				t.Fatalf("取模型失败: %v", err)
			}
			visible, err := catalog.DefaultVisibility{}.Visible(context.Background(), f.tx, f.editor, m)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want boom", err)
			}
			if visible {
				t.Fatal("读失败时不得报告可见")
			}
		})
	}
}

func TestPatchPropagatesTagAndPolicyErrors(t *testing.T) {
	t.Run("tag_repo", func(t *testing.T) {
		f := newFixture(t, true)
		f.tx.tags.getErr = boom
		_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
			AddTags: []domain.TagID{tagExtra},
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		assertNoWrites(t, f)
	})

	t.Run("policy_repo", func(t *testing.T) {
		f := newFixture(t, true)
		f.tx.policies.forTagErr = boom
		_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
			AddTags: []domain.TagID{tagExtra},
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		assertNoWrites(t, f)
	})
}

// TestPatchDedupesTagIDs 重复标签 ID 只下发一次，避免仓储重复写关联。
func TestPatchDedupesTagIDs(t *testing.T) {
	f := newFixture(t, true)
	if _, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		AddTags: []domain.TagID{tagExtra, tagExtra, tagExtra},
	}); err != nil {
		t.Fatalf("Patch 返回错误: %v", err)
	}
	if got := len(f.tx.models.patchCalls[0].Patch.AddTags); got != 1 {
		t.Fatalf("下发的 addTags 数量 = %d, want 1: %+v", got, f.tx.models.patchCalls[0].Patch.AddTags)
	}
}

func TestReviewPropagatesStateWriteError(t *testing.T) {
	f := newFixture(t, true)
	f.tx.models.setStateErr = boom
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if f.settings.catalogBumps != 0 {
		t.Fatal("状态写入失败后不应递增目录代次")
	}
}

func TestReviewPropagatesTagLookupError(t *testing.T) {
	f := newFixture(t, true)
	f.tx.tags.getErr = boom
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr(tagRating),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	assertNoWrites(t, f)
}

// TestReviewRejectsBlankRatingID 空白分级 ID 属于缺失，不是「合法标签」。
func TestReviewRejectsBlankRatingID(t *testing.T) {
	f := newFixture(t, true)
	err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{
		Approve:     true,
		RatingTagID: tagPtr("   "),
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want domain.ErrValidation", err)
	}
	assertNoWrites(t, f)
}

// TestServiceDefaultsToSystemClock 未注入时钟时仍可用（默认系统时钟，非零时间）。
func TestServiceDefaultsToSystemClock(t *testing.T) {
	f := newFixture(t, true)
	svc := catalog.New(catalog.Deps{}) // Clock 与 Visibility 都缺省
	got, err := svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("无注入时钟"),
	})
	if err != nil {
		t.Fatalf("Patch 返回错误: %v", err)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("默认时钟应给出非零时间")
	}
	if got.UpdatedAt.Location() == nil || got.UpdatedAt.Year() < 2020 {
		t.Fatalf("UpdatedAt = %v，不像系统时钟", got.UpdatedAt)
	}
}

// TestPatchPropagatesRepositoryFailure 写路径上任何一步失败都不得静默成功。
func TestPatchPropagatesRepositoryFailure(t *testing.T) {
	cases := map[string]func(f *fixture){
		"model_get":      func(f *fixture) { f.tx.models.getErr = boom },
		"patch_metadata": func(f *fixture) { f.tx.models.patchErr = boom },
		"update_key":     func(f *fixture) { f.tx.models.searchKeyErr = boom },
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			inject(f)
			_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
				DisplayName: strPtr("改名"),
			})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want boom", err)
			}
			if f.settings.catalogBumps != 0 {
				t.Fatal("链路失败后不应递增目录代次")
			}
		})
	}
}

func TestReviewPropagatesRevisionLookupAndRejectWriteErrors(t *testing.T) {
	t.Run("revision_get", func(t *testing.T) {
		f := newFixture(t, true)
		f.tx.revisions.getErr = boom
		if err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		assertNoWrites(t, f)
	})

	t.Run("reject_set_state", func(t *testing.T) {
		f := newFixture(t, true)
		f.tx.models.setStateErr = boom
		if err := f.svc.Review(context.Background(), f.tx, f.admin, revisionID, 4, app.ReviewDecision{Approve: false}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
	})
}

func TestBulkTagPropagatesMidBatchWriteFailure(t *testing.T) {
	f := newFixture(t, true)
	f.tx.models.patchErr = boom
	_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
		Items:   []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}},
		AddTags: []domain.TagID{tagExtra},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if f.settings.catalogBumps != 0 {
		t.Fatal("写入失败后不应递增目录代次")
	}
}

// TestBumpCatalogErrorPropagates 代次写失败必须上抛，否则游标会在旧代次上继续使用。
func TestBumpCatalogErrorPropagates(t *testing.T) {
	f := newFixture(t, true)
	f.settings.bumpErr = boom
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("改名"),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}
