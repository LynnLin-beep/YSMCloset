package catalog_test

import (
	"context"
	"errors"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func TestBulkTagAppliesToEveryItemInOrder(t *testing.T) {
	f := newFixture(t, true)
	res, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
		Items: []app.BulkTagItem{
			{ModelID: modelID, ExpectedRowVersion: 3},
			{ModelID: model2ID, ExpectedRowVersion: 7},
		},
		AddTags: []domain.TagID{tagExtra},
	})
	if err != nil {
		t.Fatalf("BulkTag 返回错误: %v", err)
	}
	if res == nil || len(res.Updated) != 2 {
		t.Fatalf("结果 = %+v, want 2 项", res)
	}
	if res.Updated[0].ModelID != modelID || res.Updated[0].RowVersion != 4 {
		t.Fatalf("第 1 项 = %+v, want %s/4", res.Updated[0], modelID)
	}
	if res.Updated[1].ModelID != model2ID || res.Updated[1].RowVersion != 8 {
		t.Fatalf("第 2 项 = %+v, want %s/8", res.Updated[1], model2ID)
	}
	if len(f.tx.models.patchCalls) != 2 {
		t.Fatalf("PatchMetadata 调用 %d 次, want 2", len(f.tx.models.patchCalls))
	}
	if f.settings.catalogBumps != 1 {
		t.Fatalf("整批只应递增目录代次一次, got %d", f.settings.catalogBumps)
	}
	// 标签改动已落到每个对象。
	for _, id := range []domain.ModelID{modelID, model2ID} {
		found := false
		for _, tag := range f.tx.models.tags[id] {
			if tag.ID == tagExtra {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s 未加上标签 %s: %+v", id, tagExtra, f.tx.models.tags[id])
		}
	}
}

// TestBulkTagIsAtomicOnVersionConflict 任一条版本不符 → 整批失败，且一条都不写。
func TestBulkTagIsAtomicOnVersionConflict(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
		Items: []app.BulkTagItem{
			{ModelID: modelID, ExpectedRowVersion: 3},
			{ModelID: model2ID, ExpectedRowVersion: 1},
		},
		AddTags: []domain.TagID{tagExtra},
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
	}
	assertNoWrites(t, f)
	if len(f.tx.models.tags[modelID]) != 1 {
		t.Fatalf("整批回滚后 %s 的标签不应变化: %+v", modelID, f.tx.models.tags[modelID])
	}
}

// TestBulkTagIsAtomicOnInvisibleItem 任一对象不可见 → 整批 404（与不存在不可区分）。
func TestBulkTagIsAtomicOnInvisibleItem(t *testing.T) {
	f := newFixture(t, true)
	f.vis.allow = false
	_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
		Items:   []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}},
		AddTags: []domain.TagID{tagExtra},
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
	assertNoWrites(t, f)
}

// TestBulkTagErrorPrecedence 判定顺序固定：404 → 403 → 412。
func TestBulkTagErrorPrecedence(t *testing.T) {
	t.Run("404_before_403", func(t *testing.T) {
		f := newFixture(t, true)
		_, err := f.svc.BulkTag(context.Background(), f.tx, f.viewer, app.BulkTagRequest{
			Items: []app.BulkTagItem{
				{ModelID: modelID, ExpectedRowVersion: 3},
				{ModelID: "m-missing", ExpectedRowVersion: 1},
			},
			AddTags: []domain.TagID{tagExtra},
		})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound（404 先于 403）", err)
		}
		assertNoWrites(t, f)
	})

	t.Run("403_before_412", func(t *testing.T) {
		f := newFixture(t, true)
		_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
			Items:   []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 999}},
			AddTags: []domain.TagID{tagSecret},
		})
		if !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("err = %v, want domain.ErrForbidden（403 先于 412）", err)
		}
		assertNoWrites(t, f)
	})

	t.Run("412_before_validation_of_versions", func(t *testing.T) {
		f := newFixture(t, true)
		_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
			Items:   []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 1}},
			AddTags: []domain.TagID{tagExtra},
		})
		if !errors.Is(err, domain.ErrPreconditionFailed) {
			t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
		}
		assertNoWrites(t, f)
	})
}

func TestBulkTagRequiresEditor(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.BulkTag(context.Background(), f.tx, f.viewer, app.BulkTagRequest{
		Items:   []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}},
		AddTags: []domain.TagID{tagExtra},
	})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want domain.ErrForbidden", err)
	}
	assertNoWrites(t, f)
}

func TestBulkTagRejectsControlledTags(t *testing.T) {
	for name, req := range map[string]app.BulkTagRequest{
		"restricted_add":    {Items: []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}}, AddTags: []domain.TagID{tagSecret}},
		"restricted_remove": {Items: []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}}, RemoveTags: []domain.TagID{tagSecret}},
		"rating_add":        {Items: []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}}, AddTags: []domain.TagID{tagRating}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			if _, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, req); !errors.Is(err, domain.ErrForbidden) {
				t.Fatalf("err = %v, want domain.ErrForbidden", err)
			}
			assertNoWrites(t, f)
		})
	}
}

func TestBulkTagValidatesRequest(t *testing.T) {
	many := make([]app.BulkTagItem, 0, 101)
	for i := 0; i < 101; i++ {
		many = append(many, app.BulkTagItem{ModelID: domain.ModelID("m-" + string(rune('a'+i%26)))})
	}
	cases := map[string]app.BulkTagRequest{
		"empty_items":   {AddTags: []domain.TagID{tagExtra}},
		"too_many":      {Items: many, AddTags: []domain.TagID{tagExtra}},
		"no_tag_change": {Items: []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}}},
		"same_tag_both": {
			Items:      []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}},
			AddTags:    []domain.TagID{tagExtra},
			RemoveTags: []domain.TagID{tagExtra},
		},
		"duplicate_model": {
			Items: []app.BulkTagItem{
				{ModelID: modelID, ExpectedRowVersion: 3},
				{ModelID: modelID, ExpectedRowVersion: 3},
			},
			AddTags: []domain.TagID{tagExtra},
		},
		"unknown_tag": {Items: []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}}, AddTags: []domain.TagID{"tag-missing"}},
		"missing_model_id": {
			Items:   []app.BulkTagItem{{ModelID: "", ExpectedRowVersion: 3}},
			AddTags: []domain.TagID{tagExtra},
		},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			if _, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, req); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want domain.ErrValidation", err)
			}
			assertNoWrites(t, f)
		})
	}
}

func TestBulkTagAppliesRemovals(t *testing.T) {
	f := newFixture(t, true)
	f.tx.models.tags[modelID] = append(f.tx.models.tags[modelID], domain.Tag{ID: tagExtra, Type: domain.TagCustom})
	_, err := f.svc.BulkTag(context.Background(), f.tx, f.editor, app.BulkTagRequest{
		Items:      []app.BulkTagItem{{ModelID: modelID, ExpectedRowVersion: 3}},
		RemoveTags: []domain.TagID{tagNormal},
	})
	if err != nil {
		t.Fatalf("BulkTag 返回错误: %v", err)
	}
	for _, tag := range f.tx.models.tags[modelID] {
		if tag.ID == tagNormal {
			t.Fatalf("标签 %s 应被移除: %+v", tagNormal, f.tx.models.tags[modelID])
		}
	}
}
