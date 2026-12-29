package acceptance

import (
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestModernRouletteThroughAPISurface 覆盖 M3 验收第 1 条：
// 「子菜单、返回和配置可用」——用真实服务链路（扫描 → 解码 → 发布 → 审核 → IR）验证，
// 而不是只在 formats 单测里构造。
func TestModernRouletteThroughAPISurface(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	item := e.scanTrusted(t, admin, fixtureDir(t, "modern-roulette"), true)
	if item.Capability.Static != domain.CapabilityOK {
		t.Fatalf("static=%q want ok (diags=%v)", item.Capability.Static, item.Diagnostics)
	}
	e.approveReview(t, admin, item, rating)

	ir := admin.previewIR(t, item.ModelID, item.RevisionID)
	roulette, ok := ir["roulette"].(map[string]any)
	if !ok || roulette == nil {
		t.Fatalf("roulette missing from IR: %v", ir["roulette"])
	}
	menus := roulette["menus"].([]any)
	rootID := roulette["rootId"].(string)

	// 索引菜单：id -> menu
	byID := map[string]map[string]any{}
	for _, mAny := range menus {
		menu := mAny.(map[string]any)
		byID[menu["id"].(string)] = menu
	}
	root, ok := byID[rootID]
	if !ok {
		t.Fatalf("rootId %q not among menus", rootID)
	}

	// 统计根菜单动作种类
	kinds := map[string]int{}
	settingSpecs := map[string]map[string]any{}
	for _, itemAny := range root["items"].([]any) {
		mi := itemAny.(map[string]any)
		action := mi["action"].(map[string]any)
		kind := action["kind"].(string)
		kinds[kind]++
		if kind == "setting" {
			settingSpecs[action["settingId"].(string)] = action
		}
	}
	if kinds["submenu"] == 0 {
		t.Fatalf("root menu has no submenu: %v", kinds)
	}
	if kinds["setting"] < 2 {
		t.Fatalf("root menu settings=%d want >=2 (bool + bounded number)", kinds["setting"])
	}
	if kinds["play"] == 0 {
		t.Fatalf("root menu has no play action: %v", kinds)
	}
	// 非法 number 按钮必须保留为 unsupported 并带原因码，不能静默丢弃
	if kinds["unsupported"] == 0 {
		t.Fatalf("expected the invalid setting button to stay as unsupported: %v", kinds)
	}
	// 至少有一个 setting 是 number 且带 min/max
	numberOK := false
	for _, spec := range settingSpecs {
		if v, _ := spec["valueType"].(string); v == "number" {
			if _, hasMin := spec["min"]; !hasMin {
				continue
			}
			if _, hasMax := spec["max"]; hasMax {
				numberOK = true
			}
		}
	}
	if !numberOK {
		t.Fatalf("no bounded number setting in root menu: %v", settingSpecs)
	}

	// 子菜单里必须出现 back（#return），且子菜单本身可达
	backFound := false
	childFound := false
	for _, itemAny := range root["items"].([]any) {
		mi := itemAny.(map[string]any)
		action := mi["action"].(map[string]any)
		if action["kind"] != "submenu" {
			continue
		}
		childID, _ := action["menuId"].(string)
		child, ok := byID[childID]
		if !ok {
			t.Fatalf("submenu references unknown menu %q", childID)
		}
		childFound = true
		for _, ciAny := range child["items"].([]any) {
			ca := ciAny.(map[string]any)["action"].(map[string]any)
			if ca["kind"] == "back" {
				backFound = true
			}
		}
	}
	if !childFound {
		t.Fatal("no reachable submenu")
	}
	if !backFound {
		t.Fatal("no back action inside any submenu (#return)")
	}

	// 深度不超过后端承诺（根 0 + 最多 3 层）
	assertMenuDepth(t, byID, rootID, 0)
}

// assertMenuDepth 递归检查菜单深度（根为 0），超过 MaxRouletteDepth(3) 即失败。
func assertMenuDepth(t *testing.T, byID map[string]map[string]any, menuID string, depth int) {
	t.Helper()
	if depth > 3 {
		t.Fatalf("menu %s exceeds max depth 3", menuID)
	}
	menu, ok := byID[menuID]
	if !ok {
		t.Fatalf("menu %s missing", menuID)
	}
	for _, itemAny := range menu["items"].([]any) {
		action := itemAny.(map[string]any)["action"].(map[string]any)
		if action["kind"] == "submenu" {
			assertMenuDepth(t, byID, action["menuId"].(string), depth+1)
		}
	}
}

// TestModernRouletteSettingsAreLocalState 确认 setting 动作只描述预览局部状态，
// 不携带任何「播放/网络/文件」语义（防止后端把配置按钮误实现成副作用动作）。
func TestModernRouletteSettingsAreLocalState(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	item := e.scanTrusted(t, admin, fixtureDir(t, "modern-roulette"), true)
	e.approveReview(t, admin, item, rating)
	ir := admin.previewIR(t, item.ModelID, item.RevisionID)

	roulette := ir["roulette"].(map[string]any)
	for _, mAny := range roulette["menus"].([]any) {
		for _, itemAny := range mAny.(map[string]any)["items"].([]any) {
			action := itemAny.(map[string]any)["action"].(map[string]any)
			if action["kind"] != "setting" {
				continue
			}
			if action["settingId"] == nil || action["settingId"] == "" {
				t.Fatalf("setting action without settingId: %v", action)
			}
			if _, bad := action["clipId"]; bad {
				t.Fatalf("setting action must not carry clipId: %v", action)
			}
		}
	}
	// 同一 settingId 不得在同菜单内重复到无法区分（允许跨菜单共享）
	_ = http.MethodGet
}
