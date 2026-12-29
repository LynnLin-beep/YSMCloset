package app

// 本文件测版本列表、备注（PATCH notes）与 grouped 收敛开关（Task 6，设计稿 §5.1/§5.2/§7、ADR 0003 §4.3）。
//
// 断言重点：
//   - 不可见版本不出现（与详情一致：不可见 = 不存在）；目标版本不可见 → domain.ErrNotFound；
//   - 顺序 version_sort DESC / updated_at DESC / id ASC，IsCurrent 只对传入 modelID 为 true；
//   - notes 按 rune 计长、三态语义、422 排在 404→403→412 之后；
//   - grouped 由 QueryPlanner.Parse 产出（解析产物唯一真相），且游标绑定收敛模式。

import (
	"errors"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// seedVersionGroup 造一个组：三个版本 1.0 / 1.9 / 1.10，其中 1.0 挂"只允许另一组"的受限标签。
//
// 返回组内三条版本的模型 ID，方便测试按需引用。
func seedVersionGroup(t *testing.T) (ta *testApp, groupID domain.ModelGroupID, v10, v19, v110 domain.ModelID) {
	t.Helper()
	ta = newTestApp(t)
	group, err := ta.groups.Ensure(t.Context(), "miku", "Miku", fixedNow)
	if err != nil {
		t.Fatalf("ensure group: %v", err)
	}
	groupID = group.ID

	other := domain.GroupID("grp-other")
	ta.models.add(&fakeModel{
		id: "mdl-v10", displayName: "Miku 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: groupID,
		// 受限：只授权给"另一组"，当前主体不在其中 → 该版本不可见。
		restricted: true, allowedGroups: []domain.GroupID{other},
	})
	ta.models.add(&fakeModel{
		id: "mdl-v19", displayName: "Miku 1.9", state: domain.ModelPublished,
		versionLabel: "1.9", versionSort: versionSort(1, 9, 0),
		updatedAt: fixedNow.Add(-1), rowVersion: 1, groupID: groupID,
	})
	ta.models.add(&fakeModel{
		id: "mdl-v110", displayName: "Miku 1.10", state: domain.ModelPublished,
		versionLabel: "1.10", versionSort: versionSort(1, 10, 0),
		updatedAt: fixedNow.Add(-2), rowVersion: 1, groupID: groupID,
	})
	return ta, groupID, "mdl-v10", "mdl-v19", "mdl-v110"
}

func TestVersionsHidesInvisibleVersions(t *testing.T) {
	ta, _, _, v19, v110 := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	versions, err := ta.Versions(t.Context(), p, v19)
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("len(versions) = %d, want 2（1.0 不可见，不得出现）", len(versions))
	}
	for _, v := range versions {
		if v.VersionLabel == "1.0" {
			t.Fatalf("不可见版本 1.0 出现在结果里: %+v", versions)
		}
	}
	// 1.10 必须排在 1.9 之前：数值键降序，字符串比较会把 1.10 排后。
	if versions[0].VersionLabel != "1.10" || versions[1].VersionLabel != "1.9" {
		t.Fatalf("顺序 = %q, %q；want 1.10, 1.9", versions[0].VersionLabel, versions[1].VersionLabel)
	}
	// IsCurrent 只对传入的 modelID 为 true（不是"最新版本"）。
	for _, v := range versions {
		want := v.ModelID == v19
		if v.IsCurrent != want {
			t.Fatalf("版本 %s IsCurrent = %v, want %v", v.VersionLabel, v.IsCurrent, want)
		}
	}
	if versions[0].ModelID != v110 {
		t.Fatalf("versions[0].ModelID = %q, want %q", versions[0].ModelID, v110)
	}
}

// TestPatchModelFillsVersions 锁定 PATCH 的响应与 GET 详情同构（版本面板不因保存而消失）。
//
// 为什么这条必须存在：PATCH 返回的是编辑后的 Detail，而适配器的 Detail **不填**
// Versions（JSON 字段 omitempty）。前端保存备注成功后直接 setDetail(next)，一旦
// versions 为空，版本下拉就在"保存成功"的那一刻消失——这是"写成功但界面坏了"的
// 典型回归，单元层只有这里能观察到。
func TestPatchModelFillsVersions(t *testing.T) {
	ta, _, _, _, v110 := seedVersionGroup(t)
	p := userEditor
	p.Groups = []domain.GroupID{"grp-a"}
	ctx := t.Context()

	before, err := ta.ModelDetail(ctx, p, v110)
	if err != nil {
		t.Fatalf("ModelDetail: %v", err)
	}
	notes := "引擎要求：≥ 1.20.10"
	patched, err := ta.PatchModel(ctx, p, v110, 1, PatchRequest{Notes: &notes})
	if err != nil {
		t.Fatalf("PatchModel: %v", err)
	}
	if len(patched.Versions) == 0 {
		t.Fatalf("PATCH 响应的 versions 为空（GET 有 %d 条）——前端保存备注后会丢掉版本面板", len(before.Versions))
	}
	if len(patched.Versions) != len(before.Versions) {
		t.Fatalf("PATCH versions=%d 条, GET=%d 条；两处必须同源同构",
			len(patched.Versions), len(before.Versions))
	}
	// 逐条比对 modelId：数量相同但内容不同（例如漏掉入口版本）同样是回归。
	for i, v := range before.Versions {
		if patched.Versions[i].ModelID != v.ModelID {
			t.Fatalf("versions[%d] = %s, want %s", i, patched.Versions[i].ModelID, v.ModelID)
		}
	}
	if got := patched.Notes; got != notes {
		t.Fatalf("PATCH 响应 notes=%q want %q", got, notes)
	}
}

func TestVersionsNotFoundForInvisibleTarget(t *testing.T) {
	ta, _, v10, _, _ := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	versions, err := ta.Versions(t.Context(), p, v10)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
	// 不泄露：既不能报"这个 ID 存在但你看不到"，也不能顺手返回同组其它版本。
	if len(versions) != 0 {
		t.Fatalf("不可见目标返回了 %d 条版本，want 0", len(versions))
	}
}

func TestVersionsUnknownModelNotFound(t *testing.T) {
	ta := newTestApp(t)
	if _, err := ta.Versions(t.Context(), userAdmin, "mdl-missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
}

func TestModelDetailFillsVersions(t *testing.T) {
	ta, groupID, _, _, v110 := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	detail, err := ta.ModelDetail(t.Context(), p, v110)
	if err != nil {
		t.Fatalf("ModelDetail: %v", err)
	}
	// 详情页直接用 Versions 渲染版本下拉，不能要求第二次请求（设计稿 §5.2）。
	if len(detail.Versions) != 2 {
		t.Fatalf("detail.Versions = %d 条, want 2", len(detail.Versions))
	}
	for _, v := range detail.Versions {
		if !(v.ModelID == v110) && v.IsCurrent {
			t.Fatalf("IsCurrent 落在 %s 上，want 只在 %s", v.ModelID, v110)
		}
	}
	_ = groupID
}

// ---------------------------------------------------------------------------
// PATCH /models/{id} 的 notes（设计稿 §7）
// ---------------------------------------------------------------------------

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
	if len(ta.catalog.patches) != 0 {
		t.Fatalf("超长备注不得下发给 catalog: %v", ta.catalog.patches)
	}

	// 恰好 1000 个字符必须通过（边界含在内）。
	exact := strings.Repeat("备", 1000)
	if _, err := ta.PatchModel(ctx, userEditor, "mdl-1", 3, PatchRequest{Notes: &exact}); err != nil {
		t.Fatalf("1000 字符的备注应通过，得到 %v", err)
	}
	if len(ta.catalog.patches) != 1 {
		t.Fatalf("catalog.Patch 调用 %d 次, want 1", len(ta.catalog.patches))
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

// 422 必须排在 404 → 403 → 412 之后：同一个端点不该因为"字段格式"而抢先报错，
// 让越权/不存在/版本冲突的调用方拿到误导性的首选提示。
func TestPatchNotesOrderingFollowsUnifiedPriority(t *testing.T) {
	tooLong := strings.Repeat("备", 1001)
	ctx := t.Context()

	t.Run("forbidden_before_validation", func(t *testing.T) {
		ta := seedOneModel(t)
		// 普通用户 + 超长备注 → 403（不是 422）。
		_, err := ta.PatchModel(ctx, userRegular, "mdl-1", 3, PatchRequest{Notes: &tooLong})
		if !errors.Is(err, domain.ErrForbidden) {
			t.Fatalf("err = %v, want domain.ErrForbidden", err)
		}
	})

	t.Run("not_found_before_validation", func(t *testing.T) {
		ta := seedOneModel(t)
		_, err := ta.PatchModel(ctx, userEditor, "mdl-missing", 3, PatchRequest{Notes: &tooLong})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound", err)
		}
	})

	t.Run("precondition_before_validation", func(t *testing.T) {
		ta := seedOneModel(t)
		// If-Match 不符（row_version=3，传 2）+ 超长备注 → 412。
		_, err := ta.PatchModel(ctx, userEditor, "mdl-1", 2, PatchRequest{Notes: &tooLong})
		if !errors.Is(err, domain.ErrPreconditionFailed) {
			t.Fatalf("err = %v, want domain.ErrPreconditionFailed", err)
		}
	})

	t.Run("invisible_model_is_not_found", func(t *testing.T) {
		ta := seedOneModel(t)
		ta.models.byID["mdl-1"].restricted = true
		ta.models.byID["mdl-1"].allowedGroups = []domain.GroupID{"grp-other"}
		_, err := ta.PatchModel(ctx, userEditor, "mdl-1", 3, PatchRequest{Notes: &tooLong})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want domain.ErrNotFound（不可见 = 不存在）", err)
		}
	})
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

// ---------------------------------------------------------------------------
// GET /models 的 grouped 解析与游标绑定（ADR 0003 §4.3）
// ---------------------------------------------------------------------------

// TestSearchGroupedFlagComesFromPlanner 钉住"收敛开关由 planner 写进解析产物，再交给持久层"。
//
// 观察点用 readSpec（最后一次进入模型仓储读路径的 spec）而不是 lastSpec（只有 SearchVisible 会写）：
// 代表 id 快照的未命中路径（设计稿 §11.2）已经不经过 SearchVisible，但它同样把 spec 交给
// ListRepresentativeIDs/FacetsVisible——"开关有没有丢"这件事与走哪条读路径无关。
func TestSearchGroupedFlagComesFromPlanner(t *testing.T) {
	ta := newTestApp(t)
	ctx := t.Context()

	// 默认：收敛（SearchSpec.Ungrouped 零值 = 收敛，fail-closed 方向）。
	if _, err := ta.Search(ctx, userRegular, SearchRequest{Query: "miku", Limit: 10}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	spec, ok := ta.models.readSpec()
	if !ok {
		t.Fatalf("没有任何模型仓储读路径被调用（Search/快照/分面三条都没有）")
	}
	if spec.Ungrouped {
		t.Fatalf("默认应收敛，SearchSpec.Ungrouped = true")
	}

	// grouped=false → 解析产物 Ungrouped=true，且由 planner 产生（不是 httpapi 事后改）。
	if _, err := ta.Search(ctx, userRegular, SearchRequest{Query: "miku", Limit: 10, Ungrouped: true}); err != nil {
		t.Fatalf("Search(grouped=false): %v", err)
	}
	after, _ := ta.models.readSpec()
	if !after.Ungrouped {
		t.Fatalf("grouped=false 时 SearchSpec.Ungrouped = false，收敛开关丢了")
	}
	if len(ta.planner.lastOpts) == 0 {
		t.Fatalf("解析时未收到任何 SearchOption，grouped 没有进入解析")
	}
}

// 游标必须绑定收敛模式：两种模式返回的集合不同（一行代表整组 vs 每版本一行），
// 混用 (updated_at, id) 游标会静默漏行/重复。
func TestSearchCursorBindsGroupedMode(t *testing.T) {
	ta := newTestApp(t)
	p := userRegular
	ctx := t.Context()

	// 前缀本身要有区分度：两种模式的绑定值必须不同，否则绑定等于没做。
	if cursorModeHash("h", false) == cursorModeHash("h", true) {
		t.Fatalf("收敛/逐版本的游标绑定值相同: %q", cursorModeHash("h", false))
	}

	mkCursor := func(hash string) string {
		return ta.planner.Encode(domain.CursorPosition{
			UpdatedAtMicro: fixedNow.UnixMicro(),
			ModelID:        "mdl-1",
			FilterHash:     hash,
			UserID:         string(p.UserID),
			PolicyEpoch:    ta.settings.policyEpoch,
			CatalogEpoch:   ta.settings.catalogEpoch,
		})
	}
	plain := ta.planner.FilterHash(domain.Filters{}, "miku")

	// ① 同模式可续页（回归）：收敛游标用在收敛请求上必须被接受。
	//
	// 注意"游标交给持久层"这条断言的位置变了：代表 id 快照的读路径（设计稿 §11.3）在 **app 侧**
	// 按 (updatedAt, id) 在快照里定位，游标**不下发**给适配器；只有退路（无快照 / 关缓存）
	// 才把 After 传下去。所以这里先断言"带快照的路径接受续页"，再用一个关缓存实例单独钉住
	// "退路路径确实把 After 交给了持久层"——两条路径各测各的。
	if _, err := ta.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10,
		Cursor: mkCursor(cursorModeHash(plain, false))}); err != nil {
		t.Fatalf("收敛模式下续页应成功: %v", err)
	}
	disabledCfg := DefaultConfig()
	disabledCfg.CacheDisabled = true
	noCache := newTestAppDeps(t, fixedClock{}, disabledCfg, func(*fakeAuthorizer) {})
	if _, err := noCache.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10,
		Cursor: mkCursor(cursorModeHash(plain, false))}); err != nil {
		t.Fatalf("关缓存时收敛续页应成功: %v", err)
	}
	if spec, ok := noCache.models.readSpec(); !ok || spec.After == nil {
		t.Fatalf("退路路径没有把游标传给持久层（SearchSpec.After = nil）")
	}
	// 逐版本同理。
	if _, err := ta.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10, Ungrouped: true,
		Cursor: mkCursor(cursorModeHash(plain, true))}); err != nil {
		t.Fatalf("逐版本模式下续页应成功: %v", err)
	}

	// ② 交叉使用必须失效：收敛 → 逐版本。
	if _, err := ta.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10, Ungrouped: true,
		Cursor: mkCursor(cursorModeHash(plain, false))}); !errors.Is(err, domain.ErrCursorStale) {
		t.Fatalf("收敛游标用在逐版本请求上: err = %v, want domain.ErrCursorStale", err)
	}
	// 逐版本 → 收敛。
	if _, err := ta.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10,
		Cursor: mkCursor(cursorModeHash(plain, true))}); !errors.Is(err, domain.ErrCursorStale) {
		t.Fatalf("逐版本游标用在收敛请求上: err = %v, want domain.ErrCursorStale", err)
	}

	// ③ 本改动之前签发的游标（哈希无模式前缀）一并保守失效，两种模式都不接受。
	legacy := mkCursor(plain)
	for _, ungrouped := range []bool{false, true} {
		if _, err := ta.Search(ctx, p, SearchRequest{Query: "miku", Limit: 10, Ungrouped: ungrouped,
			Cursor: legacy}); !errors.Is(err, domain.ErrCursorStale) {
			t.Fatalf("旧游标(ungrouped=%v): err = %v, want domain.ErrCursorStale", ungrouped, err)
		}
	}
}

func ptr[T any](v T) *T { return &v }
