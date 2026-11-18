package catalog_test

import (
	"context"
	"errors"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// TestPatchUpdatesDisplayNameAndSearchKey 覆盖成功路径的三个副作用：
// 写入补丁（带期望版本）、重算检索键、递增目录代次。
func TestPatchUpdatesDisplayNameAndSearchKey(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()

	got, err := f.svc.Patch(ctx, f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("  小狐  Fox  "),
		AddTags:     []domain.TagID{tagExtra},
	})
	if err != nil {
		t.Fatalf("Patch 返回错误: %v", err)
	}
	if got == nil {
		t.Fatal("Patch 返回 nil 模型")
	}
	// 名称保留原文（仅裁掉首尾空白），检索键走归一。
	if got.DisplayName != "小狐  Fox" {
		t.Fatalf("DisplayName = %q, want %q", got.DisplayName, "小狐  Fox")
	}
	if got.SearchKey != "小狐 fox" {
		t.Fatalf("SearchKey = %q, want %q", got.SearchKey, "小狐 fox")
	}
	if got.RowVersion != 4 {
		t.Fatalf("RowVersion = %d, want 4", got.RowVersion)
	}
	if !got.UpdatedAt.Equal(testNow) {
		t.Fatalf("UpdatedAt = %v, want %v", got.UpdatedAt, testNow)
	}

	if len(f.tx.models.patchCalls) != 1 {
		t.Fatalf("PatchMetadata 调用 %d 次, want 1", len(f.tx.models.patchCalls))
	}
	call := f.tx.models.patchCalls[0]
	if call.Expected != 3 {
		t.Fatalf("传给仓储的期望版本 = %d, want 3", call.Expected)
	}
	if !call.Now.Equal(testNow) {
		t.Fatalf("传给仓储的时钟 = %v, want %v", call.Now, testNow)
	}
	if got := f.tx.models.searchKeys[modelID]; got != "小狐 fox" {
		t.Fatalf("UpdateSearchKey = %q, want %q", got, "小狐 fox")
	}
	if f.settings.catalogBumps != 1 {
		t.Fatalf("catalog_epoch 递增 %d 次, want 1", f.settings.catalogBumps)
	}
}

// TestPatchKeepsNameWhenOnlyTagsChange 只改标签时不得改动显示名与检索键。
func TestPatchKeepsNameWhenOnlyTagsChange(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		AddTags: []domain.TagID{tagExtra},
	})
	if err != nil {
		t.Fatalf("Patch 返回错误: %v", err)
	}
	if got := f.tx.models.searchKeys[modelID]; got != "miku 小狐" {
		t.Fatalf("SearchKey = %q, want %q", got, "miku 小狐")
	}
}

// TestPatchRejectsRestrictedTag 受限标签（有 tag_policy）只能经审核用例修改。
func TestPatchRejectsRestrictedTag(t *testing.T) {
	for _, patch := range []domain.MetadataPatch{
		{AddTags: []domain.TagID{tagSecret}},
		{RemoveTags: []domain.TagID{tagSecret}},
	} {
		f := newFixture(t, true)
		_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, patch)
		if !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("patch %+v: err = %v, want domain.ErrForbidden", patch, err)
		}
		assertNoWrites(t, f)
	}
}

// TestPatchRejectsControlledRatingTag 年龄分级同属受控字段，普通编辑一律拒绝。
func TestPatchRejectsControlledRatingTag(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		AddTags: []domain.TagID{tagRating},
	})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want domain.ErrForbidden", err)
	}
	assertNoWrites(t, f)
}

func TestPatchRejectsVersionConflict(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 2, domain.MetadataPatch{
		DisplayName: strPtr("新名字"),
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
	}
	assertNoWrites(t, f)
}

// TestPatchPropagatesRepositoryCAS 判定与写之间的竞态由仓储 CAS 兜底。
func TestPatchPropagatesRepositoryCAS(t *testing.T) {
	f := newFixture(t, true)
	f.tx.models.patchErr = domain.ErrPreconditionFailed
	_, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("新名字"),
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
	}
	if len(f.tx.models.searchKeys) != 0 {
		t.Fatalf("写入失败后不应重算检索键: %v", f.tx.models.searchKeys)
	}
	if f.settings.catalogBumps != 0 {
		t.Fatalf("写入失败后不应递增目录代次")
	}
}

// TestPatchNotFoundAndInvisibleAreIndistinguishable 不存在与不可见对外统一 404。
func TestPatchNotFoundAndInvisibleAreIndistinguishable(t *testing.T) {
	f := newFixture(t, true)
	if _, err := f.svc.Patch(context.Background(), f.tx, f.editor, "m-missing", 1, domain.MetadataPatch{DisplayName: strPtr("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("不存在的模型: err = %v, want domain.ErrNotFound", err)
	}

	f2 := newFixture(t, true)
	f2.vis.allow = false
	if _, err := f2.svc.Patch(context.Background(), f2.tx, f2.editor, modelID, 3, domain.MetadataPatch{DisplayName: strPtr("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("不可见模型: err = %v, want domain.ErrNotFound", err)
	}
	assertNoWrites(t, f2)
}

// TestPatchVisibilityCheckedBeforeRole 顺序固定：先 404 后 403，避免向无权限者泄漏存在性。
func TestPatchVisibilityCheckedBeforeRole(t *testing.T) {
	f := newFixture(t, true)
	f.vis.allow = false
	if _, err := f.svc.Patch(context.Background(), f.tx, f.viewer, modelID, 3, domain.MetadataPatch{DisplayName: strPtr("x")}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound（404 先于 403）", err)
	}
}

func TestPatchRequiresEditorRole(t *testing.T) {
	f := newFixture(t, true)
	_, err := f.svc.Patch(context.Background(), f.tx, f.viewer, modelID, 3, domain.MetadataPatch{DisplayName: strPtr("x")})
	if !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("err = %v, want domain.ErrForbidden", err)
	}
	assertNoWrites(t, f)
}

// TestPatchRejectsInvalidInput 请求级校验：未知标签、空名称、同时增删同一标签。
func TestPatchRejectsInvalidInput(t *testing.T) {
	cases := map[string]domain.MetadataPatch{
		"unknown_tag":         {AddTags: []domain.TagID{"tag-missing"}},
		"blank_name":          {DisplayName: strPtr("   ")},
		"empty_name":          {DisplayName: strPtr("")},
		"add_and_remove_same": {AddTags: []domain.TagID{tagExtra}, RemoveTags: []domain.TagID{tagExtra}},
	}
	for name, patch := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			if _, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, patch); !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("err = %v, want domain.ErrValidation", err)
			}
			assertNoWrites(t, f)
		})
	}
}

// TestPatchToleratesMissingSettingsRepo 仓储不提供 SettingsRepo 时仍可成功（不 panic）。
func TestPatchToleratesMissingSettingsRepo(t *testing.T) {
	f := newFixture(t, false)
	if _, err := f.svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{
		DisplayName: strPtr("改名"),
	}); err != nil {
		t.Fatalf("Patch 返回错误: %v", err)
	}
	if got := f.tx.models.searchKeys[modelID]; got != "改名" {
		t.Fatalf("SearchKey = %q, want %q", got, "改名")
	}
}

func assertNoWrites(t *testing.T, f *fixture) {
	t.Helper()
	if len(f.tx.models.patchCalls) != 0 {
		t.Fatalf("不应调用 PatchMetadata: %+v", f.tx.models.patchCalls)
	}
	if len(f.tx.models.setStates) != 0 {
		t.Fatalf("不应调用 SetState: %+v", f.tx.models.setStates)
	}
	if len(f.tx.models.searchKeys) != 0 {
		t.Fatalf("不应调用 UpdateSearchKey: %+v", f.tx.models.searchKeys)
	}
	if len(f.tx.revisions.publishCalls) != 0 {
		t.Fatalf("不应调用 Publish: %+v", f.tx.revisions.publishCalls)
	}
	if f.settings.catalogBumps != 0 {
		t.Fatalf("不应递增目录代次: %d", f.settings.catalogBumps)
	}
}
