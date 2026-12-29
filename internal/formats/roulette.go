package formats

import (
	"context"
	"encoding/json"
	"path"
	"strconv"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 轮盘诊断码（稳定大写字面量；对外只暴露这些码，不回显原始路径）。
const (
	// CodeReturnAtRoot：`#return`（RouletteReturnLabel）出现在根菜单。
	// 根菜单没有"上一级"，该槽位被丢弃并记此诊断。丢弃是规范化而不是失败，
	// 因此它**不**把 wheel 能力降为 partial。
	CodeReturnAtRoot = "RETURN_AT_ROOT"
	// CodeMenuDepthExceeded：子菜单嵌套深度超过 MaxRouletteDepth
	// （根菜单深度 0，第 1 层分组菜单深度 1）。该槽位标 unsupported，不继续递归。
	CodeMenuDepthExceeded = "MENU_DEPTH_EXCEEDED"
	// CodeMenuCycle：分组直接或间接引用自己（A→B→A）。环上的槽位标 unsupported，
	// 展开在检测到环时立即停止，绝不无限递归。
	CodeMenuCycle = "MENU_CYCLE"
	// CodeMissingSettingKey：extra_animation_buttons 条目没有 key，
	// 无法得到稳定的 settingId，因此保留禁用槽。
	CodeMissingSettingKey = "MISSING_SETTING_KEY"
	// CodeInvalidSettingBounds：number 型配置按钮缺少 min/max、非有限或 min > max。
	// 不静默当成 0..1，只给禁用槽 + 此原因码。
	CodeInvalidSettingBounds = "INVALID_SETTING_BOUNDS"
	// CodeUnsupportedSettingType：value_type 既不是 bool 也不是 number（含空值）。
	CodeUnsupportedSettingType = "UNSUPPORTED_SETTING_TYPE"
)

// ---------------------------------------------------------------------------
// 清单声明（现代 manifest.json 与旧版 extra_animation.json 共用）
// ---------------------------------------------------------------------------

type extraAnimation struct {
	Name      string `json:"name"`
	Animation string `json:"animation"`
	Icon      string `json:"icon"`
}

type rouletteGroup struct {
	Name       string   `json:"name"`
	Animations []string `json:"animations"`
}

type rouletteDoc struct {
	ExtraAnimations []extraAnimation       `json:"extra_animations"`
	Groups          []rouletteGroup        `json:"extra_animation_classify"`
	ExtraButtons    []ExtraAnimationButton `json:"extra_animation_buttons"`
}

type rouletteSource struct {
	items   []extraAnimation
	groups  []rouletteGroup
	buttons []ExtraAnimationButton
}

// loadRoulette 生成轮盘菜单；返回是否存在不可用槽位（用于 wheel=partial）。
//
// 展开规则（设计稿 §6，M3 承诺范围）：
//   - 每个 extra_animation_classify 分组生成一页子菜单。分组 animations 里出现
//     **另一个已声明的分组名**时，生成指向该分组的 submenu 槽位，而不是缺失片段。
//   - 清单条目 name 或 animation 等于 RouletteReturnLabel（"#return"）表示"返回上一级"：
//     子菜单内部生成 back 动作；根菜单没有上一级，直接丢弃并记 RETURN_AT_ROOT。
//   - extra_animation_buttons 在根菜单生成 setting 槽位，只改浏览器侧局部状态：
//     bool 合法；number 必须有有限且 min ≤ max 的边界，否则保留禁用槽 +
//     INVALID_SETTING_BOUNDS（不静默当成 0..1）；缺 key → MISSING_SETTING_KEY；
//     其他 value_type → UNSUPPORTED_SETTING_TYPE。
//   - 深度：根菜单深度 0，第一层分组菜单深度 1；超过 MaxRouletteDepth →
//     unsupported + MENU_DEPTH_EXCEEDED；分组互引成环 → unsupported + MENU_CYCLE。
//     环检测只看当前递归栈，已构建的分组可被多处引用（共享同一菜单页）而不再展开。
//   - 缺片段沿用原口径：unsupported + CodeMissingClip，并使 wheel=partial。
//   - 槽位顺序（根菜单）：分组子菜单（声明顺序）→ 配置按钮（清单顺序）→ 普通条目（清单顺序）。
//   - 菜单 ID 只与输入顺序有关（menu:root、menu:classify.<声明序号>），同输入同 ID；
//     槽位 Slot 始终是 0..n-1 的连续值。
func loadRoulette(manifest manifestDoc, entries []Entry, ctx context.Context, c Container, lim Limits, m *RawModel) bool {
	src := rouletteSource{
		items:   manifest.ExtraAnimation,
		groups:  manifest.ExtraAnimationClass,
		buttons: manifest.ExtraAnimationButtons,
	}
	if rel, ok := firstEntry(entries, isRouletteFile); ok {
		if raw, err := c.Read(ctx, rel, lim.MaxEntryBytes); err == nil {
			var doc rouletteDoc
			if jsonErr := json.Unmarshal(raw, &doc); jsonErr == nil {
				src.items = append(src.items, doc.ExtraAnimations...)
				src.groups = append(src.groups, doc.Groups...)
				src.buttons = append(src.buttons, doc.ExtraButtons...)
			} else {
				m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
					Code:    CodeBrokenAnimation,
					ScopeID: "file:" + path.Base(rel),
					Message: "roulette definition is not valid json",
				})
			}
		}
	}
	if len(src.items) == 0 && len(src.groups) == 0 && len(src.buttons) == 0 {
		return false
	}

	b := &rouletteBuilder{
		clipSet:    make(map[string]bool, len(m.Animations)),
		byName:     make(map[string]extraAnimation, len(src.items)),
		groups:     make(map[string]rouletteGroup, len(src.groups)),
		groupIndex: make(map[string]int, len(src.groups)),
		built:      map[string]string{},
		nonEmpty:   map[string]bool{},
		inProgress: map[string]bool{},
		claimed:    map[string]bool{},
		diags:      &m.Diagnostics,
	}
	for _, a := range m.Animations {
		b.clipSet[a.ID] = true
	}
	root := b.build(src)

	m.Menus = append(m.Menus, root)
	m.Menus = append(m.Menus, b.submenus...)
	return b.missing
}

// ---------------------------------------------------------------------------
// 展开
// ---------------------------------------------------------------------------

type rouletteBuilder struct {
	clipSet map[string]bool
	byName  map[string]extraAnimation
	// groups 按名字索引分组声明；order/index 保存首次声明顺序，用于稳定菜单 ID。
	groups     map[string]rouletteGroup
	order      []string
	groupIndex map[string]int
	// built 记录已构建分组 → 菜单 ID；nonEmpty 记录该分组是否有可用槽位。
	built    map[string]string
	nonEmpty map[string]bool
	// inProgress 是当前递归栈（环检测）；claimed 记录已被子菜单认领的条目名。
	inProgress map[string]bool
	claimed    map[string]bool
	submenus   []RawMenu
	missing    bool
	diags      *[]domain.Diagnostic
}

func (b *rouletteBuilder) diag(code, scopeID, message string) {
	*b.diags = append(*b.diags, domain.Diagnostic{Code: code, ScopeID: scopeID, Message: message})
}

// appendItem 追加槽位并写入连续 Slot；超过每页上限时记 MENU_TRUNCATED。
func (b *rouletteBuilder) appendItem(menu *RawMenu, item RawMenuItem) bool {
	if len(menu.Items) >= maxMenuItems {
		b.diag(CodeMenuTruncated, menu.ID, "menu slots exceeded the first-release limit")
		return false
	}
	item.Slot = len(menu.Items)
	menu.Items = append(menu.Items, item)
	return true
}

// build 生成根菜单，并把子菜单登记到 b.submenus。
func (b *rouletteBuilder) build(src rouletteSource) RawMenu {
	for _, it := range src.items {
		if _, ok := b.byName[it.Name]; ok {
			continue // 同名条目：先声明者生效（与旧版一致）
		}
		b.byName[it.Name] = it
	}
	for _, g := range src.groups {
		if g.Name == "" {
			continue // 无名分组无法被引用，忽略
		}
		if _, ok := b.groups[g.Name]; ok {
			continue // 重复分组名：先声明者生效
		}
		b.groups[g.Name] = g
		b.groupIndex[g.Name] = len(b.order)
		b.order = append(b.order, g.Name)
	}

	root := RawMenu{ID: "menu:root"}
	// 1) 分组子菜单（声明顺序）。空分组与旧版一致：不生成根条目。
	for _, name := range b.order {
		item, ok := b.groupRef(name, 0)
		if !ok {
			continue
		}
		if !b.appendItem(&root, item) {
			break
		}
	}
	// 2) 配置按钮：放在分组之后、普通条目之前（manifest 顺序）。
	for i, btn := range src.buttons {
		item, ok := b.settingItem(btn, i)
		if !ok {
			b.missing = true
		}
		if !b.appendItem(&root, item) {
			break
		}
	}
	// 3) 普通条目（manifest 顺序）；根菜单里的 #return 丢弃并记诊断。
	for _, it := range src.items {
		if b.claimed[it.Name] {
			continue
		}
		if isReturnEntry(it) {
			b.diag(CodeReturnAtRoot, "menu:root", "return slot is meaningless at the root menu and was dropped")
			continue
		}
		item, ok := b.plainItem(it)
		if !ok {
			b.missing = true
		}
		if !b.appendItem(&root, item) {
			break
		}
	}
	return root
}

// groupRef 生成指向分组的 submenu 槽位。parentDepth 是包含该槽位的菜单深度（根 = 0）。
//
// ok=false 表示这里没有可用子菜单（分组不存在/为空/超限/成环）；此时返回的槽位是
// 禁用占位：子菜单里保留它并给出原因码，根菜单里由调用方跳过。
func (b *rouletteBuilder) groupRef(name string, parentDepth int) (RawMenuItem, bool) {
	label := plainLabel(name, "未命名分组")
	if _, ok := b.groups[name]; !ok {
		b.diag(CodeMissingClip, "group:"+sanitizeID(name), "submenu target group is not declared")
		return unsupportedItem(label, CodeMissingClip), false
	}
	// 环检测先于深度：成环时给 MENU_CYCLE 比"深度超限"更能说明原因。
	if b.inProgress[name] {
		b.diag(CodeMenuCycle, "group:"+sanitizeID(name),
			"group references itself directly or indirectly; slot disabled")
		return unsupportedItem(label, CodeMenuCycle), false
	}
	next := parentDepth + 1
	if next > MaxRouletteDepth {
		b.diag(CodeMenuDepthExceeded, "group:"+sanitizeID(name),
			"submenu nesting exceeds MaxRouletteDepth; slot disabled")
		return unsupportedItem(label, CodeMenuDepthExceeded), false
	}
	if _, done := b.built[name]; !done && len(b.submenus)+1 >= maxMenus {
		// 与旧版一致的上限口径：1 页根菜单 + 最多 maxMenus-1 页子菜单。
		b.diag(CodeMenuTruncated, "group:"+sanitizeID(name),
			"menu count exceeded the first-release limit")
		return unsupportedItem(label, CodeMenuTruncated), false
	}
	id, usable := b.groupMenu(name, next)
	if !usable {
		// 分组里没有任何可用条目：按缺失处理，保留禁用槽。
		return unsupportedItem(label, CodeMissingClip), false
	}
	return RawMenuItem{Label: label, Action: RawAction{Kind: "submenu", MenuID: id}}, true
}

// groupMenu 构建（或复用）分组菜单页；depth 是该页的深度（根的子菜单为 1）。
func (b *rouletteBuilder) groupMenu(name string, depth int) (string, bool) {
	if id, ok := b.built[name]; ok {
		return id, b.nonEmpty[name]
	}
	g := b.groups[name]
	id := "menu:classify." + strconv.Itoa(b.groupIndex[name])

	b.inProgress[name] = true
	menu := RawMenu{ID: id, Label: g.Name}
	for _, ref := range g.Animations {
		item := b.resolveRef(ref, depth)
		if !b.appendItem(&menu, item) {
			break
		}
	}
	delete(b.inProgress, name)

	usable := len(menu.Items) > 0
	b.built[name] = id
	b.nonEmpty[name] = usable
	if usable {
		b.submenus = append(b.submenus, menu)
	}
	return id, usable
}

// resolveRef 把一个分组条目引用解析成槽位。
// ref 可能是 #return、另一个分组名，或清单里的条目名。
func (b *rouletteBuilder) resolveRef(ref string, parentDepth int) RawMenuItem {
	// #return 直接写在分组里：子菜单内就是"返回上一级"。
	if ref == RouletteReturnLabel {
		return RawMenuItem{Label: RouletteReturnLabel, Action: RawAction{Kind: "back"}}
	}
	// 分组名优先于同名条目：分组引用展开为子菜单。
	if _, isGroup := b.groups[ref]; isGroup {
		item, ok := b.groupRef(ref, parentDepth)
		if !ok {
			b.missing = true
		}
		return item
	}
	it, ok := b.byName[ref]
	if !ok {
		b.diag(CodeMissingClip, "clip:"+sanitizeID(ref),
			"wheel slot references an animation that is not available")
		b.missing = true
		return unsupportedItem(plainLabel(ref, "unsupported"), CodeMissingClip)
	}
	b.claimed[ref] = true
	if isReturnEntry(it) {
		// 条目本身声明为 #return（name 或 animation）：子菜单内为 back。
		return RawMenuItem{Label: animationLabel(it), Action: RawAction{Kind: "back"}}
	}
	item, ok2 := b.plainItem(it)
	if !ok2 {
		b.missing = true
	}
	return item
}

// plainItem 把普通 extra animation 条目转成 play 槽位（片段缺失则禁用）。
func (b *rouletteBuilder) plainItem(it extraAnimation) (RawMenuItem, bool) {
	label := animationLabel(it)
	if it.Animation != "" && b.clipSet[it.Animation] {
		return RawMenuItem{Label: label, Action: RawAction{Kind: "play", ClipID: it.Animation}}, true
	}
	b.diag(CodeMissingClip, "clip:"+sanitizeID(it.Animation),
		"wheel slot references an animation that is not available")
	return unsupportedItem(label, CodeMissingClip), false
}

// settingItem 把配置按钮转成根菜单里的 setting 槽位。
//
// 支持子集：bool（无 min/max）、number（必须有有限且 min ≤ max 的边界）。
// 其余情形一律保留禁用槽 + 原因码（设计稿 §6「对未知控件保留禁用槽，给出原因」）。
func (b *rouletteBuilder) settingItem(btn ExtraAnimationButton, idx int) (RawMenuItem, bool) {
	label := strings.TrimSpace(btn.Name)
	if label == "" {
		label = strings.TrimSpace(btn.Key)
	}
	if label == "" {
		label = "setting." + strconv.Itoa(idx)
	}
	scopeKey := sanitizeID(btn.Key)
	if scopeKey == "" {
		scopeKey = "slot." + strconv.Itoa(idx)
	}
	scope := "setting:" + scopeKey

	if strings.TrimSpace(btn.Key) == "" {
		b.diag(CodeMissingSettingKey, scope, "extra_animation_buttons entry has no key")
		return unsupportedItem(label, CodeMissingSettingKey), false
	}
	settingID := sanitizeID(btn.Key)
	switch strings.ToLower(strings.TrimSpace(btn.ValueType)) {
	case "bool":
		return RawMenuItem{Label: label, Action: RawAction{
			Kind:      "setting",
			SettingID: settingID,
			ValueType: "bool",
		}}, true
	case "number":
		if btn.Min == nil || btn.Max == nil || !finite(*btn.Min) || !finite(*btn.Max) || *btn.Min > *btn.Max {
			b.diag(CodeInvalidSettingBounds, scope,
				"number setting requires finite bounds with min <= max")
			return unsupportedItem(label, CodeInvalidSettingBounds), false
		}
		lo, hi := *btn.Min, *btn.Max
		return RawMenuItem{Label: label, Action: RawAction{
			Kind:      "setting",
			SettingID: settingID,
			ValueType: "number",
			Min:       &lo,
			Max:       &hi,
		}}, true
	default:
		b.diag(CodeUnsupportedSettingType, scope, "value_type must be bool or number")
		return unsupportedItem(label, CodeUnsupportedSettingType), false
	}
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

// isReturnEntry 报告清单条目是否表示"返回上一级"：
// 保留标签可以写在 name 或 animation 任一端口上。
func isReturnEntry(it extraAnimation) bool {
	return it.Name == RouletteReturnLabel || it.Animation == RouletteReturnLabel
}

// animationLabel 是普通条目的显示名：name 优先，退回 animation，再退回占位。
func animationLabel(it extraAnimation) string {
	if it.Name != "" {
		return it.Name
	}
	if it.Animation != "" {
		return it.Animation
	}
	return "unsupported"
}

// plainLabel 收敛空标签（IR 要求 label 非空）。
func plainLabel(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// unsupportedItem 构造禁用占位槽（保留位置并暴露原因码，不静默隐藏）。
func unsupportedItem(label, reason string) RawMenuItem {
	return RawMenuItem{
		Label:  plainLabel(label, "unsupported"),
		Action: RawAction{Kind: "unsupported", Reason: reason},
	}
}
