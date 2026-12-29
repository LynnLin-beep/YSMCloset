package app

// 本文件测模型组管理用例（Task 6，设计稿 §5.1/§5.3/§9）。
//
// 口径（裁决照抄）：
//   - 组操作要求编辑者及以上 → domain.ErrForbidden；
//   - 组不存在、或组内成员对主体全不可见 → domain.ErrNotFound（不泄露存在性）；
//   - 并入后同组出现相同 version_label：与可见成员重复 → domain.ErrDuplicateVersion
//     （对外 409 DUPLICATE_VERSION），只与不可见成员重复 → 通用 domain.ErrConflict
//     （对外 409 CONFLICT，不透露冲突标签），两者都**不写库**；
//   - 人工并入/拆出都置 models.group_locked=1；
//   - 拆出的新组标题 = 原组标题 + "（拆分）"；
//   - 审计 group.merge / group.split / group.rename，detail 含组 id 与成员数。

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// seedTwoGroups 造两个组：
//   - "miku" 组：Miku 1.0（可见）；
//   - "rin" 组：Rin 2.0（可见）。
//
// 另有一个只对"另一组"可见的版本 mdl-hidden，用于不可见性断言。
func seedTwoGroups(t *testing.T) (ta *testApp, miku, rin domain.ModelGroupID) {
	t.Helper()
	ta = newTestApp(t)
	mikuGroup, err := ta.groups.Ensure(t.Context(), "miku", "Miku", fixedNow)
	if err != nil {
		t.Fatalf("ensure miku: %v", err)
	}
	rinGroup, err := ta.groups.Ensure(t.Context(), "rin", "Rin", fixedNow)
	if err != nil {
		t.Fatalf("ensure rin: %v", err)
	}
	ta.models.add(&fakeModel{
		id: "mdl-miku-10", displayName: "Miku 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: mikuGroup.ID,
	})
	ta.models.add(&fakeModel{
		id: "mdl-rin-20", displayName: "Rin 2.0", state: domain.ModelPublished,
		versionLabel: "2.0", versionSort: versionSort(2, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: rinGroup.ID,
	})
	ta.models.add(&fakeModel{
		id: "mdl-hidden", displayName: "Hidden 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: rinGroup.ID,
		restricted: true, allowedGroups: []domain.GroupID{"grp-other"},
	})
	return ta, mikuGroup.ID, rinGroup.ID
}

func TestGroupOpsRequireEditor(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	ctx := t.Context()

	if err := ta.MergeGroup(ctx, userRegular, miku, []domain.ModelID{"mdl-rin-20"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("MergeGroup as viewer: err = %v, want ErrForbidden", err)
	}
	if err := ta.SplitGroup(ctx, userRegular, miku, []domain.ModelID{"mdl-miku-10"}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("SplitGroup as viewer: err = %v, want ErrForbidden", err)
	}
	if err := ta.RenameGroup(ctx, userRegular, miku, "新的标题"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("RenameGroup as viewer: err = %v, want ErrForbidden", err)
	}
	if len(ta.groups.assigns) != 0 || len(ta.groups.renames) != 0 {
		t.Fatalf("越权请求不得写库: assigns=%v renames=%v", ta.groups.assigns, ta.groups.renames)
	}
}

func TestListGroupsIsAdminOnly(t *testing.T) {
	ta, _, _ := seedTwoGroups(t)

	if _, err := ta.ListGroups(t.Context(), userEditor); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("ListGroups as editor: err = %v, want ErrForbidden", err)
	}
	groups, err := ta.ListGroups(t.Context(), userAdmin)
	if err != nil {
		t.Fatalf("ListGroups as admin: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("len(groups) = %d, want 2（miku 与 rin）", len(groups))
	}
	// 管理端视图：成员数是全量，不受可见性收敛影响（端口注释的第 3 条）。
	for _, g := range groups {
		if g.GroupKey == "rin" && g.MemberCount != 2 {
			t.Fatalf("rin.MemberCount = %d, want 2（含不可见成员）", g.MemberCount)
		}
	}
}

func TestGroupOpsUnknownGroupNotFound(t *testing.T) {
	ta, _, _ := seedTwoGroups(t)
	ctx := t.Context()

	if err := ta.MergeGroup(ctx, userEditor, "mg-missing", []domain.ModelID{"mdl-miku-10"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("MergeGroup unknown group: err = %v, want ErrNotFound", err)
	}
	if err := ta.RenameGroup(ctx, userEditor, "mg-missing", "标题"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RenameGroup unknown group: err = %v, want ErrNotFound", err)
	}
	if err := ta.SplitGroup(ctx, userEditor, "mg-missing", []domain.ModelID{"mdl-miku-10"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("SplitGroup unknown group: err = %v, want ErrNotFound", err)
	}
}

// 组内成员对主体全不可见 → 与"组不存在"同形：404。
func TestGroupOpsAllMembersInvisibleNotFound(t *testing.T) {
	ta := newTestApp(t)
	g, err := ta.groups.Ensure(t.Context(), "secret", "Secret", fixedNow)
	if err != nil {
		t.Fatalf("ensure secret: %v", err)
	}
	ta.models.add(&fakeModel{
		id: "mdl-secret-10", displayName: "Secret 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: g.ID,
		restricted: true, allowedGroups: []domain.GroupID{"grp-other"},
	})
	p := userAdmin
	p.Groups = []domain.GroupID{"grp-a"}

	// 管理员也不能借管理权读取：组对主体全不可见就是 404。
	if err := ta.RenameGroup(t.Context(), p, g.ID, "标题"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RenameGroup all-invisible: err = %v, want ErrNotFound", err)
	}
}

// 并入不允许把不可见模型"吸"进可见组：否则可以借并入动作确认某个 ID 存在。
func TestMergeGroupRejectsInvisibleModel(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	p := userEditor
	p.Groups = []domain.GroupID{"grp-a"}

	if err := ta.MergeGroup(t.Context(), p, miku, []domain.ModelID{"mdl-hidden"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if len(ta.groups.assigns) != 0 {
		t.Fatalf("被拒的并入不得写库: %v", ta.groups.assigns)
	}
}

func TestMergeGroupDuplicateVersionConflict(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	// mdl-rin-20 的版本号改成与 miku 组内的 1.0 相同。
	ta.models.byID["mdl-rin-20"].versionLabel = "1.0"

	err := ta.MergeGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-rin-20"})
	// 与**可见**成员重复：保留专用哨兵，前端处置仍是"先改版本号再并"。
	if !errors.Is(err, domain.ErrDuplicateVersion) {
		t.Fatalf("err = %v, want domain.ErrDuplicateVersion（与可见成员重复）", err)
	}
	if len(ta.groups.assigns) != 0 {
		t.Fatalf("冲突时不得写库: %v", ta.groups.assigns)
	}
	if _, ok := ta.audit.find("group.merge"); ok {
		t.Fatalf("冲突时不得写审计: %v", ta.audit.actions())
	}
}

// TestMergeGroupDuplicateVersionResponsesAreIndistinguishable 锁定"重复版本号"校验不能当预言机用。
//
// 历史（这次改掉的那一版）：只与**不可见**成员重复回通用 ErrConflict，与可见成员重复回
// ErrDuplicateVersion，注释称这样"不透露隐藏成员存在"。但它自己就是泄漏——
// 两种响应一比，编辑者对任意标签都能确认"组里有个我看不见的成员正好用它"，
// 而且是精确的 1 bit，不需要任何猜测。
//
// 现在的裁决：三条出口（与可见成员重复 / 只与不可见成员重复 / 与本次一并并入的成员重复）
// 全部回同一个哨兵、同一句错误串，错误串里也不含版本号。
//
// 残留推断（有意接受）：拒绝本身说明"这个号被某个成员占着"——把唯一性建在全量组员上
// 就必然如此（见 rejectDuplicateVersionLabels 的注释）。
func TestMergeGroupDuplicateVersionResponsesAreIndistinguishable(t *testing.T) {
	// 形状 A：只与**不可见**成员重复（真正的隐藏成员 2.0）。
	taHidden, mikuHidden, _ := seedTwoGroups(t)
	taHidden.models.add(&fakeModel{
		id: "mdl-miku-hidden", displayName: "Miku 2.0 (hidden)", state: domain.ModelPublished,
		versionLabel: "2.0", versionSort: versionSort(2, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: mikuHidden,
		restricted: true, allowedGroups: []domain.GroupID{"grp-other"},
	})
	taHidden.models.byID["mdl-rin-20"].versionLabel = "2.0"
	errHidden := taHidden.MergeGroup(t.Context(), userEditor, mikuHidden, []domain.ModelID{"mdl-rin-20"})

	// 形状 B（对照组）：与**可见**成员重复（组内的 1.0）。
	taVisible, mikuVisible, _ := seedTwoGroups(t)
	taVisible.models.byID["mdl-rin-20"].versionLabel = "1.0"
	errVisible := taVisible.MergeGroup(t.Context(), userEditor, mikuVisible, []domain.ModelID{"mdl-rin-20"})

	if !errors.Is(errHidden, domain.ErrDuplicateVersion) {
		t.Fatalf("隐藏成员重复 err = %v, want domain.ErrDuplicateVersion", errHidden)
	}
	if !errors.Is(errVisible, domain.ErrDuplicateVersion) {
		t.Fatalf("可见成员重复 err = %v, want domain.ErrDuplicateVersion", errVisible)
	}
	// 关键断言：两种形状的响应必须**一模一样**，否则"不同 = 隐藏成员存在"。
	if errHidden.Error() != errVisible.Error() {
		t.Fatalf("两种重复的响应可区分，等于泄露隐藏成员是否占用了该版本号：\n  hidden:  %q\n  visible: %q",
			errHidden.Error(), errVisible.Error())
	}
	if strings.Contains(errHidden.Error(), "2.0") || strings.Contains(errVisible.Error(), "1.0") {
		t.Fatalf("错误串泄露了版本号: %q / %q", errHidden.Error(), errVisible.Error())
	}
	for name, ta := range map[string]*testApp{"hidden": taHidden, "visible": taVisible} {
		if len(ta.groups.assigns) != 0 {
			t.Fatalf("%s: 冲突时不得写库: %v", name, ta.groups.assigns)
		}
		if _, ok := ta.audit.find("group.merge"); ok {
			t.Fatalf("%s: 冲突时不得写审计: %v", name, ta.audit.actions())
		}
	}
}

// 空版本号不算重复：多个"未标版本"的版本可以同组（ADR 0003 §2.2）。
func TestMergeGroupAllowsEmptyVersionLabels(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	ta.models.add(&fakeModel{
		id: "mdl-miku-unlabeled", displayName: "Miku", state: domain.ModelPublished,
		versionLabel: "", versionSort: 0, updatedAt: fixedNow, rowVersion: 1, groupID: miku,
	})
	ta.models.byID["mdl-rin-20"].versionLabel = ""

	if err := ta.MergeGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-rin-20"}); err != nil {
		t.Fatalf("MergeGroup: %v", err)
	}
}

func TestMergeGroupAssignsLockedAndAudits(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)

	if err := ta.MergeGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-rin-20"}); err != nil {
		t.Fatalf("MergeGroup: %v", err)
	}
	if len(ta.groups.assigns) != 1 {
		t.Fatalf("assigns = %d 次, want 1", len(ta.groups.assigns))
	}
	got := ta.groups.assigns[0]
	if got.groupID != miku {
		t.Fatalf("assign groupID = %q, want %q", got.groupID, miku)
	}
	if !got.locked {
		t.Fatalf("人工并入必须写 group_locked=1（否则 ingest 会覆盖人工决定）")
	}
	// 成员真的换组了：rin 组只剩不可见的 mdl-hidden。
	if ta.models.byID["mdl-rin-20"].groupID != miku {
		t.Fatalf("mdl-rin-20 仍属 %q, want %q", ta.models.byID["mdl-rin-20"].groupID, miku)
	}

	ev, ok := ta.audit.find("group.merge")
	if !ok {
		t.Fatalf("缺审计 group.merge: %v", ta.audit.actions())
	}
	if ev.ObjectType != "group" || ev.ObjectID != string(miku) {
		t.Fatalf("审计对象 = %s/%s, want group/%s", ev.ObjectType, ev.ObjectID, miku)
	}
	if !strings.Contains(ev.Detail, string(miku)) || !strings.Contains(ev.Detail, "models=1") {
		t.Fatalf("审计 detail = %q, want 含组 id 与成员数", ev.Detail)
	}
}

func TestSplitGroupCreatesSuffixedGroup(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)

	if err := ta.SplitGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-miku-10"}); err != nil {
		t.Fatalf("SplitGroup: %v", err)
	}
	if len(ta.groups.assigns) != 1 {
		t.Fatalf("assigns = %d 次, want 1", len(ta.groups.assigns))
	}
	split := ta.groups.assigns[0]
	if split.groupID == miku {
		t.Fatalf("拆出必须换到新组，而不是留在原组")
	}
	if !split.locked {
		t.Fatalf("拆出也必须写 group_locked=1")
	}
	newGroup := ta.groups.byID[split.groupID]
	if newGroup == nil {
		t.Fatalf("拆出的目标组不存在: %v", ta.groups.byID)
	}
	if newGroup.title != "Miku（拆分）" {
		t.Fatalf("新组标题 = %q, want %q", newGroup.title, "Miku（拆分）")
	}
	// 新组键必须与原组不同，否则 Ensure 会命中同一个组，"拆出"等于没动。
	if newGroup.key == "miku" {
		t.Fatalf("新组键 = %q，与原组相同", newGroup.key)
	}
	if ta.models.byID["mdl-miku-10"].groupID != split.groupID {
		t.Fatalf("拆出的模型仍属 %q", ta.models.byID["mdl-miku-10"].groupID)
	}

	ev, ok := ta.audit.find("group.split")
	if !ok {
		t.Fatalf("缺审计 group.split: %v", ta.audit.actions())
	}
	if !strings.Contains(ev.Detail, string(miku)) || !strings.Contains(ev.Detail, "models=1") {
		t.Fatalf("审计 detail = %q, want 含原组 id 与成员数", ev.Detail)
	}
}

// 拆出未签入的目标模型（不在该组内）→ 409：请求的成员关系不成立，
// 与"资源状态不允许"同类，不是 404（模型是可见的，不存在泄密）。
func TestSplitGroupRejectsNonMember(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)

	err := ta.SplitGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-rin-20"})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("err = %v, want domain.ErrConflict", err)
	}
	if len(ta.groups.assigns) != 0 {
		t.Fatalf("被拒的拆出不得写库: %v", ta.groups.assigns)
	}
}

func TestSplitGroupEmptyListIsNoop(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	before := len(ta.groups.byID)

	if err := ta.SplitGroup(t.Context(), userEditor, miku, nil); err != nil {
		t.Fatalf("SplitGroup(nil): %v", err)
	}
	if len(ta.groups.byID) != before {
		t.Fatalf("空拆出不得建组: %v", ta.groups.byID)
	}
	if len(ta.groups.assigns) != 0 {
		t.Fatalf("空拆出不得写库: %v", ta.groups.assigns)
	}
}

func TestRenameGroupMarksManualAndAudits(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)

	if err := ta.RenameGroup(t.Context(), userEditor, miku, "  初音未来  "); err != nil {
		t.Fatalf("RenameGroup: %v", err)
	}
	// 标题裁掉首尾空白后落库（与 displayName 同口径）。
	if got := ta.groups.byID[miku].title; got != "初音未来" {
		t.Fatalf("title = %q, want 初音未来", got)
	}
	// manual=1：自动分组此后不得覆盖人工标题（spec §3.1）。
	if !ta.groups.byID[miku].manual {
		t.Fatalf("manual = false, want true")
	}
	ev, ok := ta.audit.find("group.rename")
	if !ok {
		t.Fatalf("缺审计 group.rename: %v", ta.audit.actions())
	}
	if ev.ObjectType != "group" || ev.ObjectID != string(miku) {
		t.Fatalf("审计对象 = %s/%s, want group/%s", ev.ObjectType, ev.ObjectID, miku)
	}
	// detail 与 merge/split 同形状：group=<id> models=<n>，另带新标题。
	if !strings.Contains(ev.Detail, string(miku)) || !strings.Contains(ev.Detail, "models=1") {
		t.Fatalf("审计 detail = %q, want 含组 id 与成员数", ev.Detail)
	}
	if !strings.Contains(ev.Detail, "初音未来") {
		t.Fatalf("审计 detail = %q, want 含新标题", ev.Detail)
	}
}

// 404 先于 422：组不可见时不该先挑标题的毛病（统一错误优先级 404 → 403 → 422）。
func TestRenameGroupNotFoundBeforeBlankTitle(t *testing.T) {
	ta, _, _ := seedTwoGroups(t)

	err := ta.RenameGroup(t.Context(), userEditor, "mg-missing", "   ")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound（404 先于 422）", err)
	}
}

// 组操作同样受批量上限保护：没有上限时一个请求就能塞进任意多 ID，
// 每个 ID 两次查询 + 整组扫描全在同一写事务里。
func TestGroupOpsRejectOversizedBatch(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)
	ta.cfg.BulkTagLimit = 2
	ids := func(n int) []domain.ModelID {
		out := make([]domain.ModelID, n)
		for i := range out {
			out[i] = domain.ModelID("mdl-" + string(rune('a'+i)))
		}
		return out
	}

	// 超限 → 422，且不写库。
	for name, fn := range map[string]func() error{
		"merge": func() error { return ta.MergeGroup(t.Context(), userEditor, miku, ids(3)) },
		"split": func() error { return ta.SplitGroup(t.Context(), userEditor, miku, ids(3)) },
	} {
		err := fn()
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("%s: err = %v, want *domain.ValidationError", name, err)
		}
		if len(ve.Fields) == 0 || ve.Fields[0].Field != "modelIds" || ve.Fields[0].Reason != "too many items" {
			t.Fatalf("%s: fields = %+v, want {modelIds too many items}", name, ve.Fields)
		}
	}
	if len(ta.groups.assigns) != 0 {
		t.Fatalf("超限请求不得写库: %v", ta.groups.assigns)
	}

	// 边界值（= 上限）必须放行：不能把上限本身判成超限。
	if err := ta.MergeGroup(t.Context(), userEditor, miku, []domain.ModelID{"mdl-rin-20", "mdl-miku-10"}); err != nil {
		t.Fatalf("恰好上限的并入应通过，得到 %v", err)
	}
}

func TestRenameGroupRejectsBlankTitle(t *testing.T) {
	ta, miku, _ := seedTwoGroups(t)

	err := ta.RenameGroup(t.Context(), userEditor, miku, "   ")
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *domain.ValidationError", err)
	}
	if len(ve.Fields) == 0 || ve.Fields[0].Field != "title" {
		t.Fatalf("fields = %+v, want field=title", ve.Fields)
	}
	if len(ta.groups.renames) != 0 {
		t.Fatalf("非法标题不得写库: %v", ta.groups.renames)
	}
}

func TestSplitGroupTitleCapsLength(t *testing.T) {
	longTitle := strings.Repeat("模", maxGroupTitleRunes)
	got := splitGroupTitle(longTitle)
	if !strings.HasSuffix(got, splitTitleSuffix) {
		t.Fatalf("splitGroupTitle 未保留后缀: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > maxGroupTitleRunes {
		t.Fatalf("splitGroupTitle 长度 = %d runes，超出上限 %d", n, maxGroupTitleRunes)
	}
}
