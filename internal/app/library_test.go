package app

// 本文件测 library.go 的两处变更（Task 6）：
//   - PATCH /models/{id} 的 notes 字段（长度按 rune 计、三态语义、审计 model.notes_update）；
//   - GET /models 的 grouped 解析：收敛开关必须由 QueryPlanner.Parse 产出
//     （解析产物唯一真相，httpapi 不得事后改 spec）。

import (
	"errors"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

func seedOneModel(t *testing.T) *testApp {
	t.Helper()
	ta := newTestApp(t)
	ta.models.add(&fakeModel{
		id: "mdl-1", displayName: "Miku 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 3,
	})
	return ta
}

func TestPatchNotesValidatesLength(t *testing.T) {
	ta := seedOneModel(t)
	ctx := t.Context()

	// 1001 个**字符**：若按字节算，3003 字节会先被拒——所以这里同时验证"按 rune 计"。
	tooLong := strings.Repeat("备", 1001)
	_, err := ta.PatchModel(ctx, userEditor, "mdl-1", 3, PatchRequest{Notes: &tooLong})
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *domain.ValidationError", err)
	}
	if len(ve.Fields) == 0 || ve.Fields[0].Field != "notes" || ve.Fields[0].Reason != "too long" {
		t.Fatalf("fields = %+v, want {notes too long}", ve.Fields)
	}

	// 恰好 1000 个字符必须通过（边界含在内）。
	exact := strings.Repeat("备", 1000)
	if _, err := ta.PatchModel(ctx, userEditor, "mdl-1", 3, PatchRequest{Notes: &exact}); err != nil {
		t.Fatalf("1000 字符的备注应通过，得到 %v", err)
	}
	if len(ta.catalog.patches) != 1 {
		t.Fatalf("catalog.Patch 调用 %d 次, want 1（超长的那次不得下发）", len(ta.catalog.patches))
	}
	if got := ta.catalog.patches[0].Notes; got == nil || *got != exact {
		t.Fatalf("下发给 MetadataPatch.Notes 的值不对: %v", got)
	}
	ev, ok := ta.audit.find("model.notes_update")
	if !ok {
		t.Fatalf("缺审计 model.notes_update: %v", ta.audit.actions())
	}
	if ev.ObjectType != "model" || ev.ObjectID != "mdl-1" {
		t.Fatalf("审计对象 = %s/%s, want model/mdl-1", ev.ObjectType, ev.ObjectID)
	}
}

// notes 是三态字段：nil = 不改动，空串 = 清空，非空 = 覆盖。
// 用 string 无法区分"不改"与"清空"（PATCH 不带 notes 会抹掉既有备注）。
func TestPatchNotesKeepsThreeStates(t *testing.T) {
	ta := seedOneModel(t)
	ctx := t.Context()
	ta.models.byID["mdl-1"].notes = "引擎要求：≥ 1.20"

	// 不带 notes：既有备注必须原样保留。
	if _, err := ta.PatchModel(ctx, userEditor, "mdl-1", 3, PatchRequest{DisplayName: ptr("Miku 2.0")}); err != nil {
		t.Fatalf("PatchModel: %v", err)
	}
	if got := ta.models.byID["mdl-1"].notes; got != "引擎要求：≥ 1.20" {
		t.Fatalf("notes = %q, want 原备注不变", got)
	}
	// 不写 notes 就不该有 notes_update 审计（审计要能反映"谁改了什么"）。
	if _, ok := ta.audit.find("model.notes_update"); ok {
		t.Fatalf("未改 notes 却写了 model.notes_update: %v", ta.audit.actions())
	}

	// 显式空串：清空。
	ta.models.byID["mdl-1"].rowVersion = 4
	if _, err := ta.PatchModel(ctx, userEditor, "mdl-1", 4, PatchRequest{Notes: ptr("")}); err != nil {
		t.Fatalf("PatchModel(clear): %v", err)
	}
	if got := ta.models.byID["mdl-1"].notes; got != "" {
		t.Fatalf("notes = %q, want 空串（清空）", got)
	}
}

func TestSearchGroupedFlagComesFromPlanner(t *testing.T) {
	ta := newTestApp(t)
	ctx := t.Context()

	// 默认：收敛（SearchSpec.Ungrouped 零值 = 收敛，fail-closed 方向）。
	if _, err := ta.Search(ctx, userRegular, SearchRequest{Query: "miku", Limit: 10}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if ta.models.lastSpec == nil {
		t.Fatalf("SearchVisible 未被调用")
	}
	if ta.models.lastSpec.Ungrouped {
		t.Fatalf("默认应收敛，SearchSpec.Ungrouped = true")
	}

	// grouped=false → 解析产物 Ungrouped=true，且由 planner 产生（不是 httpapi 事后改）。
	if _, err := ta.Search(ctx, userRegular, SearchRequest{Query: "miku", Limit: 10, Ungrouped: true}); err != nil {
		t.Fatalf("Search(grouped=false): %v", err)
	}
	if !ta.models.lastSpec.Ungrouped {
		t.Fatalf("grouped=false 时 SearchSpec.Ungrouped = false，收敛开关丢了")
	}
	if len(ta.planner.lastOpts) == 0 {
		t.Fatalf("解析时未收到任何 SearchOption，grouped 没有进入解析")
	}
}

func ptr[T any](v T) *T { return &v }
