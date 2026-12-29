package formats_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
	"github.com/LynnLin-beep/YSMCloset/internal/preview"
)

// fixtureModernRoulette 是 M3 现代轮盘合成样本包。
const fixtureModernRoulette = "../../fixtures/synthetic/modern-roulette/mr"

func irMenu(t *testing.T, ir *preview.IR, id string) preview.Menu {
	t.Helper()
	for _, menu := range ir.Roulette.Menus {
		if menu.ID == id {
			return menu
		}
	}
	ids := make([]string, 0, len(ir.Roulette.Menus))
	for _, menu := range ir.Roulette.Menus {
		ids = append(ids, menu.ID)
	}
	t.Fatalf("menu %q not found in %v", id, ids)
	return preview.Menu{}
}

func irActionKinds(ir *preview.IR) map[string]int {
	out := map[string]int{}
	for _, menu := range ir.Roulette.Menus {
		for _, item := range menu.Items {
			out[item.Action.Kind]++
		}
	}
	return out
}

// 端到端：fixtures/synthetic/modern-roulette 走 LoadModel → Normalize，
// IR 侧（internal/preview）未做任何改动即可表达 setting / back / 嵌套 submenu。
func TestModernRouletteEndToEndIR(t *testing.T) {
	raw, err := formats.LoadModel(context.Background(),
		formats.SourceSnapshot{Path: fixtureModernRoulette, Kind: domain.FileDir},
		formats.DefaultLimits())
	if err != nil {
		t.Fatalf("LoadModel error = %v", err)
	}

	encoded, err := preview.Normalize(raw, preview.IDs{ModelID: "model-modern", RevisionID: "rev-modern"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	if diags, valErr := preview.NewValidator().Validate(encoded); valErr != nil {
		t.Fatalf("normalized IR failed validation: %v (diags %+v)", valErr, diags)
	}

	var ir preview.IR
	if err := json.Unmarshal(encoded, &ir); err != nil {
		t.Fatalf("unmarshal IR: %v", err)
	}
	if ir.Roulette == nil {
		t.Fatal("roulette is nil, want menus from the modern manifest")
	}
	if ir.Roulette.RootID != "menu:root" {
		t.Fatalf("rootId = %q, want menu:root", ir.Roulette.RootID)
	}
	if got := len(ir.Roulette.Menus); got != 3 {
		t.Fatalf("menus = %d, want root + 动作 + 更多", got)
	}

	kinds := irActionKinds(&ir)
	for _, want := range []string{"play", "submenu", "back", "setting", "unsupported"} {
		if kinds[want] == 0 {
			t.Fatalf("IR has no %q action: kinds=%v", want, kinds)
		}
	}

	root := irMenu(t, &ir, "menu:root")
	// 根：submenu 动作 → submenu 更多 → bool setting → number setting → 非法 number → play。
	if len(root.Items) != 6 {
		t.Fatalf("root items = %d, want 6: %+v", len(root.Items), root.Items)
	}
	if root.Items[0].Action.Kind != "submenu" || root.Items[0].Action.MenuID == nil ||
		*root.Items[0].Action.MenuID != "menu:classify.0" {
		t.Fatalf("root item[0] = %+v, want submenu menu:classify.0", root.Items[0].Action)
	}
	if root.Items[1].Action.Kind != "submenu" || root.Items[1].Action.MenuID == nil ||
		*root.Items[1].Action.MenuID != "menu:classify.1" {
		t.Fatalf("root item[1] = %+v, want submenu menu:classify.1", root.Items[1].Action)
	}

	// 配置按钮：bool 无边界；number 带 0.5..2。
	boolSetting := root.Items[2].Action
	if boolSetting.Kind != "setting" || boolSetting.SettingID == nil || *boolSetting.SettingID != "shadow" ||
		boolSetting.ValueType == nil || *boolSetting.ValueType != "bool" {
		t.Fatalf("bool setting = %+v", boolSetting)
	}
	if boolSetting.Min != nil || boolSetting.Max != nil {
		t.Fatalf("bool setting carries bounds: %+v", boolSetting)
	}
	numSetting := root.Items[3].Action
	if numSetting.Kind != "setting" || numSetting.SettingID == nil || *numSetting.SettingID != "scale" ||
		numSetting.ValueType == nil || *numSetting.ValueType != "number" {
		t.Fatalf("number setting = %+v", numSetting)
	}
	if numSetting.Min == nil || *numSetting.Min != 0.5 || numSetting.Max == nil || *numSetting.Max != 2.0 {
		t.Fatalf("number setting bounds = %v..%v, want 0.5..2", numSetting.Min, numSetting.Max)
	}
	// 非法 number 按钮保留禁用槽，原因码原样透传。
	bad := root.Items[4].Action
	if bad.Kind != "unsupported" || bad.ReasonCode == nil || *bad.ReasonCode != formats.CodeInvalidSettingBounds {
		t.Fatalf("invalid bounds slot = %+v, want unsupported/%s", bad, formats.CodeInvalidSettingBounds)
	}
	if root.Items[5].Action.Kind != "play" {
		t.Fatalf("root item[5] = %+v, want play", root.Items[5].Action)
	}

	// 嵌套子菜单：更多 → 动作 仍指向同一页；子菜单内部有 back。
	more := irMenu(t, &ir, "menu:classify.1")
	if len(more.Items) != 3 {
		t.Fatalf("更多 items = %+v, want 3", more.Items)
	}
	nested := more.Items[0].Action
	if nested.Kind != "submenu" || nested.MenuID == nil || *nested.MenuID != "menu:classify.0" {
		t.Fatalf("nested submenu = %+v, want menu:classify.0", nested)
	}
	if more.Items[2].Action.Kind != "back" {
		t.Fatalf("submenu back = %+v, want back", more.Items[2].Action)
	}

	// 根菜单里的 #return 只留诊断，不出槽位。
	var returnAtRoot bool
	for _, w := range ir.Warnings {
		if w.Code == formats.CodeReturnAtRoot {
			returnAtRoot = true
		}
	}
	if !returnAtRoot {
		t.Fatalf("warnings = %+v, want %s carried into IR", ir.Warnings, formats.CodeReturnAtRoot)
	}
}
