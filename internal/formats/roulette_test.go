package formats

import (
	"reflect"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// fixtureModernRoulette 是 M3 现代轮盘的合成样本包（manifest 形态）。
const fixtureModernRoulette = "../../fixtures/synthetic/modern-roulette/mr"

// 现代清单轮盘（M3）的合成输入：几何/动画/纹理固定，只有清单随用例变化。

const rouletteGeom = `{"format_version":"1.12.0","minecraft:geometry":[{"description":` +
	`{"identifier":"geometry.modern","texture_width":32,"texture_height":32},` +
	`"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[4,4,4],"uv":[0,0]}]}]}]}`

const rouletteAnim = `{"format_version":"1.8.0","animations":{` +
	`"idle":{"animation_length":2,"loop":true,"bones":{"root":{"rotation":{"0.0":[0,0,0]}}}},` +
	`"wave":{"animation_length":1,"loop":false,"bones":{"root":{"rotation":{"0.0":[0,0,0]}}}},` +
	`"sit":{"animation_length":0.5,"loop":"hold_on_last_frame","bones":{"root":{"rotation":{"0.0":[0,0,0]}}}}}}`

// manifestWith 拼一份现代清单；三段分别是 extra_animation / classify / buttons 的 JSON 数组内容。
func manifestWith(extra, classify, buttons string) string {
	return `{"format_version":"2.0.0","textures":[{"id":"texture","path":"texture.png"}],` +
		`"extra_animation":[` + extra + `],` +
		`"extra_animation_classify":[` + classify + `],` +
		`"extra_animation_buttons":[` + buttons + `]}`
}

func rouletteModel(t *testing.T, manifest string) *RawModel {
	t.Helper()
	dir := writeTree(t, map[string][]byte{
		"manifest.json":        []byte(manifest),
		"geometry.modern.json": []byte(rouletteGeom),
		"animation.json":       []byte(rouletteAnim),
		"texture.png":          pngBytes(t, 4, 4),
	})
	return loadModel(t, dir, DefaultLimits())
}

func menuByID(t *testing.T, m *RawModel, id string) RawMenu {
	t.Helper()
	for _, menu := range m.Menus {
		if menu.ID == id {
			return menu
		}
	}
	t.Fatalf("menu %q not found in %v", id, menuIDsOf(m))
	return RawMenu{}
}

func menuIDsOf(m *RawModel) []string {
	out := make([]string, 0, len(m.Menus))
	for _, menu := range m.Menus {
		out = append(out, menu.ID)
	}
	return out
}

func diagnosticsWith(m *RawModel, code string) []domain.Diagnostic {
	var out []domain.Diagnostic
	for _, d := range m.Diagnostics {
		if d.Code == code {
			out = append(out, d)
		}
	}
	return out
}

// assertContiguousSlots 校验槽位是 0..n-1 的连续值（IR 以槽位定位）。
func assertContiguousSlots(t *testing.T, menu RawMenu) {
	t.Helper()
	for i, item := range menu.Items {
		if item.Slot != i {
			t.Fatalf("menu %q slot[%d] = %d, want %d (items=%+v)", menu.ID, i, item.Slot, i, menu.Items)
		}
	}
}

// 三种配置按钮状态：bool 合法、number 合法、number 缺边界非法（另有缺 key / 类型未知）。
func TestRouletteSettingButtons(t *testing.T) {
	m := rouletteModel(t, manifestWith(``, ``,
		`{"name":"阴影","key":"shadow","value_type":"bool"},`+
			`{"name":"缩放","key":"scale","value_type":"number","min":0.5,"max":2.0},`+
			`{"name":"倾斜","key":"tilt","value_type":"number","min":0.2},`+
			`{"name":"没键","value_type":"bool"},`+
			`{"name":"角度","key":"angle","value_type":"vec2"}`))

	if len(m.Menus) != 1 || m.Menus[0].ID != "menu:root" {
		t.Fatalf("menus = %v, want only menu:root", menuIDsOf(m))
	}
	root := menuByID(t, m, "menu:root")
	assertContiguousSlots(t, root)
	if len(root.Items) != 5 {
		t.Fatalf("root items = %d, want 5 (three buttons kept as slots): %+v", len(root.Items), root.Items)
	}

	// 1) bool：setting，无 min/max。
	boolItem := root.Items[0]
	if boolItem.Action.Kind != "setting" || boolItem.Action.SettingID != "shadow" || boolItem.Action.ValueType != "bool" {
		t.Fatalf("bool setting = %+v, want setting/shadow/bool", boolItem.Action)
	}
	if boolItem.Action.Min != nil || boolItem.Action.Max != nil {
		t.Fatalf("bool setting must not carry bounds: %+v", boolItem.Action)
	}

	// 2) number 合法：setting，带 min/max。
	numItem := root.Items[1]
	if numItem.Action.Kind != "setting" || numItem.Action.SettingID != "scale" || numItem.Action.ValueType != "number" {
		t.Fatalf("number setting = %+v, want setting/scale/number", numItem.Action)
	}
	if numItem.Action.Min == nil || *numItem.Action.Min != 0.5 || numItem.Action.Max == nil || *numItem.Action.Max != 2.0 {
		t.Fatalf("number bounds = %v..%v, want 0.5..2", numItem.Action.Min, numItem.Action.Max)
	}

	// 3) number 缺 max：禁用槽 + INVALID_SETTING_BOUNDS（不得静默当成 0..1）。
	boundsItem := root.Items[2]
	if boundsItem.Action.Kind != "unsupported" || boundsItem.Action.Reason != CodeInvalidSettingBounds {
		t.Fatalf("missing bounds = %+v, want unsupported/%s", boundsItem.Action, CodeInvalidSettingBounds)
	}
	if len(diagnosticsWith(m, CodeInvalidSettingBounds)) != 1 {
		t.Fatalf("diagnostics = %+v, want one %s", m.Diagnostics, CodeInvalidSettingBounds)
	}

	// 4) 缺 key。
	keyItem := root.Items[3]
	if keyItem.Action.Kind != "unsupported" || keyItem.Action.Reason != CodeMissingSettingKey {
		t.Fatalf("missing key = %+v, want unsupported/%s", keyItem.Action, CodeMissingSettingKey)
	}

	// 5) 未知 value_type。
	typeItem := root.Items[4]
	if typeItem.Action.Kind != "unsupported" || typeItem.Action.Reason != CodeUnsupportedSettingType {
		t.Fatalf("unknown type = %+v, want unsupported/%s", typeItem.Action, CodeUnsupportedSettingType)
	}

	if m.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", m.Capabilities.Static)
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial (three disabled slots)", m.Capabilities.Wheel)
	}
}

// #return：子菜单内部生成 back，根菜单里的 #return 丢弃并记 RETURN_AT_ROOT。
func TestRouletteReturnInSubmenuVersusRoot(t *testing.T) {
	m := rouletteModel(t, manifestWith(
		`{"name":"挥手","animation":"wave"},`+
			`{"name":"返回","animation":"#return"},`+
			`{"name":"#return","animation":"wave"},`+
			`{"name":"回到根","animation":"#return"}`,
		`{"name":"动作","animations":["挥手","返回","#return"]}`, ``))

	root := menuByID(t, m, "menu:root")
	assertContiguousSlots(t, root)
	// 根菜单只有分组子菜单；两条未被子菜单认领的 #return 条目被丢弃。
	if len(root.Items) != 1 || root.Items[0].Action.Kind != "submenu" {
		t.Fatalf("root items = %+v, want a single submenu slot", root.Items)
	}
	if got := len(diagnosticsWith(m, CodeReturnAtRoot)); got != 2 {
		t.Fatalf("RETURN_AT_ROOT diagnostics = %d, want 2 (name and animation forms): %+v",
			got, m.Diagnostics)
	}

	sub := menuByID(t, m, "menu:classify.0")
	assertContiguousSlots(t, sub)
	if len(sub.Items) != 3 {
		t.Fatalf("submenu items = %+v, want play + back + back", sub.Items)
	}
	if sub.Items[0].Action.Kind != "play" || sub.Items[0].Action.ClipID != "wave" {
		t.Fatalf("submenu item[0] = %+v, want play wave", sub.Items[0])
	}
	// animation == "#return" 的条目在子菜单里是 back。
	if sub.Items[1].Action.Kind != "back" {
		t.Fatalf("submenu item[1] = %+v, want back (animation == #return)", sub.Items[1])
	}
	// 引用字面量 "#return" 同样是 back。
	if sub.Items[2].Action.Kind != "back" {
		t.Fatalf("submenu item[2] = %+v, want back (literal #return)", sub.Items[2])
	}

	// 丢弃根菜单的 #return 属于规范化而非失败：不降级为 partial。
	if m.Capabilities.Wheel != domain.CapabilityOK {
		t.Fatalf("wheel = %q, want ok (dropping #return is not a defect): %+v",
			m.Capabilities.Wheel, m.Diagnostics)
	}
}

// 嵌套分组：分组 animations 里出现另一个分组名 → submenu，而不是缺失片段。
func TestRouletteNestedGroups(t *testing.T) {
	m := rouletteModel(t, manifestWith(
		`{"name":"挥手","animation":"wave"},{"name":"坐下","animation":"sit"}`,
		`{"name":"动作","animations":["挥手"]},`+
			`{"name":"更多","animations":["动作","坐下","不存在"]}`,
		``))

	// 每个分组最多一页：根 + 2 个分组页，嵌套引用共享同一页而不复制。
	if len(m.Menus) != 3 {
		t.Fatalf("menus = %v, want root + two group pages", menuIDsOf(m))
	}

	root := menuByID(t, m, "menu:root")
	assertContiguousSlots(t, root)
	if len(root.Items) != 2 {
		t.Fatalf("root items = %+v, want two submenus", root.Items)
	}
	if root.Items[0].Action.Kind != "submenu" || root.Items[0].Action.MenuID != "menu:classify.0" {
		t.Fatalf("root item[0] = %+v, want submenu menu:classify.0", root.Items[0])
	}
	if root.Items[1].Action.Kind != "submenu" || root.Items[1].Action.MenuID != "menu:classify.1" {
		t.Fatalf("root item[1] = %+v, want submenu menu:classify.1", root.Items[1])
	}

	more := menuByID(t, m, "menu:classify.1")
	assertContiguousSlots(t, more)
	if len(more.Items) != 3 {
		t.Fatalf("more items = %+v, want nested submenu + play + disabled", more.Items)
	}
	// 嵌套分组引用：指向同一页，不是缺失片段。
	nested := more.Items[0]
	if nested.Action.Kind != "submenu" || nested.Action.MenuID != "menu:classify.0" {
		t.Fatalf("nested group slot = %+v, want submenu menu:classify.0", nested.Action)
	}
	if more.Items[1].Action.Kind != "play" || more.Items[1].Action.ClipID != "sit" {
		t.Fatalf("more item[1] = %+v, want play sit", more.Items[1])
	}
	// 未知名字仍按缺失片段处理。
	missing := more.Items[2]
	if missing.Action.Kind != "unsupported" || missing.Action.Reason != CodeMissingClip {
		t.Fatalf("missing slot = %+v, want unsupported/%s", missing.Action, CodeMissingClip)
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial (one missing clip)", m.Capabilities.Wheel)
	}
}

// 深度上限：根=0，第 1 层分组菜单=1；超过 MaxRouletteDepth 只给禁用槽，不继续递归。
func TestRouletteDepthExceeded(t *testing.T) {
	m := rouletteModel(t, manifestWith(
		`{"name":"挥手","animation":"wave"}`,
		`{"name":"G0","animations":["G1"]},`+
			`{"name":"G1","animations":["G2"]},`+
			`{"name":"G2","animations":["G3"]},`+
			`{"name":"G3","animations":["G4"]},`+
			`{"name":"G4","animations":["挥手"]}`,
		``))

	// G0(1) → G1(2) → G2(3) → G3 会到深度 4，超限。
	diags := diagnosticsWith(m, CodeMenuDepthExceeded)
	if len(diags) == 0 {
		t.Fatalf("diagnostics = %+v, want %s", m.Diagnostics, CodeMenuDepthExceeded)
	}
	g2 := menuByID(t, m, "menu:classify.2")
	assertContiguousSlots(t, g2)
	last := g2.Items[len(g2.Items)-1]
	if last.Action.Kind != "unsupported" || last.Action.Reason != CodeMenuDepthExceeded {
		t.Fatalf("G2 slot for G3 = %+v, want unsupported/%s", last.Action, CodeMenuDepthExceeded)
	}
	// 展开必须有界：每个分组最多一页。
	if len(m.Menus) > 6 {
		t.Fatalf("menus = %d, want a bounded expansion (<= groups+1)", len(m.Menus))
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial", m.Capabilities.Wheel)
	}
}

// 成环：A→B→A 与自引用 A→A 都只给禁用槽，不无限递归、不 panic。
func TestRouletteCycleDetected(t *testing.T) {
	m := rouletteModel(t, manifestWith(
		``,
		`{"name":"A","animations":["B"]},`+
			`{"name":"B","animations":["A"]},`+
			`{"name":"C","animations":["C"]}`,
		``))

	if len(diagnosticsWith(m, CodeMenuCycle)) < 2 {
		t.Fatalf("diagnostics = %+v, want %s for both mutual and self reference", m.Diagnostics, CodeMenuCycle)
	}
	// 有界：每页最多出现一次（3 个分组 + 1 个根页）。
	if len(m.Menus) > 4 {
		t.Fatalf("menus = %v, want no duplicated pages from cycles", menuIDsOf(m))
	}
	for _, menu := range m.Menus {
		assertContiguousSlots(t, menu)
		for _, item := range menu.Items {
			if item.Action.Kind == "submenu" && item.Action.MenuID == menu.ID {
				t.Fatalf("menu %q references itself", menu.ID)
			}
		}
	}
	c := menuByID(t, m, "menu:classify.2")
	if len(c.Items) != 1 || c.Items[0].Action.Reason != CodeMenuCycle {
		t.Fatalf("self-referencing slot = %+v, want unsupported/%s", c.Items, CodeMenuCycle)
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial", m.Capabilities.Wheel)
	}
}

// 菜单 ID 稳定：同一输入两次加载得到完全相同的菜单（ID、顺序、槽位）。
func TestRouletteMenuIDsAreStable(t *testing.T) {
	manifest := manifestWith(
		`{"name":"挥手","animation":"wave"},{"name":"坐下","animation":"sit"}`,
		`{"name":"动作","animations":["挥手"]},{"name":"更多","animations":["动作","坐下"]}`,
		`{"name":"阴影","key":"shadow","value_type":"bool"}`)
	dir := writeTree(t, map[string][]byte{
		"manifest.json":        []byte(manifest),
		"geometry.modern.json": []byte(rouletteGeom),
		"animation.json":       []byte(rouletteAnim),
		"texture.png":          pngBytes(t, 4, 4),
	})
	first := loadModel(t, dir, DefaultLimits())
	second := loadModel(t, dir, DefaultLimits())

	if !reflect.DeepEqual(first.Menus, second.Menus) {
		t.Fatalf("menus are not stable across loads:\nfirst =%+v\nsecond=%+v", first.Menus, second.Menus)
	}
	if first.Menus[0].ID != "menu:root" {
		t.Fatalf("menus[0] = %q, want menu:root first", first.Menus[0].ID)
	}
	for _, menu := range first.Menus {
		assertContiguousSlots(t, menu)
	}
}

// 端到端（示例样本）：fixtures/synthetic/modern-roulette 的菜单结构。
func TestLoadModelModernRouletteFixture(t *testing.T) {
	m := loadModel(t, fixtureModernRoulette, DefaultLimits())

	if m.Match.Family != FamilyPlainDir {
		t.Fatalf("family = %q, want plain_dir", m.Match.Family)
	}
	if m.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", m.Capabilities.Static)
	}
	// 样本故意有一个缺边界的 number 按钮：wheel 必须如实降级为 partial。
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial: %+v", m.Capabilities.Wheel, m.Diagnostics)
	}
	if got := len(diagnosticsWith(m, CodeReturnAtRoot)); got != 1 {
		t.Fatalf("RETURN_AT_ROOT = %d, want 1: %+v", got, m.Diagnostics)
	}

	root := menuByID(t, m, "menu:root")
	assertContiguousSlots(t, root)
	// 根：分组子菜单 ×2 → 配置按钮 ×3 → 普通条目 ×1。
	if len(root.Items) != 6 {
		t.Fatalf("root items = %d, want 6: %+v", len(root.Items), root.Items)
	}
	wantKinds := []string{"submenu", "submenu", "setting", "setting", "unsupported", "play"}
	for i, want := range wantKinds {
		if got := root.Items[i].Action.Kind; got != want {
			t.Fatalf("root item[%d].kind = %q, want %q (%+v)", i, got, want, root.Items[i].Action)
		}
	}
	if root.Items[2].Action.ValueType != "bool" || root.Items[3].Action.ValueType != "number" {
		t.Fatalf("root settings = %+v,%+v", root.Items[2].Action, root.Items[3].Action)
	}
	if *root.Items[3].Action.Min != 0.5 || *root.Items[3].Action.Max != 2.0 {
		t.Fatalf("root number bounds = %v..%v", root.Items[3].Action.Min, root.Items[3].Action.Max)
	}
	if root.Items[4].Action.Reason != CodeInvalidSettingBounds {
		t.Fatalf("root item[4] = %+v, want %s", root.Items[4].Action, CodeInvalidSettingBounds)
	}
	if root.Items[5].Action.ClipID != "animation.ymm_synthetic_modern.idle" {
		t.Fatalf("root item[5] = %+v, want play idle", root.Items[5].Action)
	}

	actions := menuByID(t, m, "menu:classify.0")
	if len(actions.Items) != 2 {
		t.Fatalf("动作 items = %+v, want two plays", actions.Items)
	}
	more := menuByID(t, m, "menu:classify.1")
	assertContiguousSlots(t, more)
	if len(more.Items) != 3 {
		t.Fatalf("更多 items = %+v, want nested submenu + play + back", more.Items)
	}
	if more.Items[0].Action.Kind != "submenu" || more.Items[0].Action.MenuID != "menu:classify.0" {
		t.Fatalf("更多 item[0] = %+v, want nested submenu", more.Items[0].Action)
	}
	if more.Items[2].Action.Kind != "back" {
		t.Fatalf("更多 item[2] = %+v, want back", more.Items[2].Action)
	}
}
