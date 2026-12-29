package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/modelversion"
)

// 本文件是「版本组」语义的 SQLite 侧用例（ADR 0003、设计稿 §3/§4）。
//
// 与 internal/persistence/mariadb/groups_test.go 是**同一组断言**：两个适配器必须
// 逐条等价（tests/parity 做逐字段比对，这里做单后端的行为钉住，便于定位是谁错了）。
// 断言集必须两侧同步：只在一侧新增断言，等价性就退化成口号——锁定行的两条断言
// （同值重扫幂等、缺行+负排序键的判定顺序）就曾只存在于本文件，后已补到 MariaDB 侧。
// 两边的 SQL 方言差异只在拼接/补零/哈希写法（SQLite 用 `||` 与 `printf`，MariaDB 用
// CONCAT 与 SHA2），占位符两边都是 `?`；语义必须一致：
//   - 收敛=「可见集先按组聚合，再按代表版本主键回表」；
//   - 代表版本=version_sort 最大 → updated_at 最新 → id 最小；
//   - versionCount 只数可见版本；Ungrouped 时恒为 1。

// versionGroupFixture 是版本组测试的共用数据：
//
//	同组三个版本：Miku Hatsune_1.0 / _1.9 / _1.10（全部 published）
//	标签：shared 挂三版本（分面计数用）；restricted 只允许 group-other。
//
// 组键与版本号一律由 modelversion.Parse 产出：适配器不自己解释版本号，
// 否则"同一个文件在不同入口算出不同的组键"。
type versionGroupFixture struct {
	db *DB

	groupKey string
	title    string

	shared     domain.TagID
	restricted domain.TagID
	otherGroup domain.GroupID

	v10, v19, v110 domain.ModelID
}

func newVersionGroupFixture(t *testing.T) *versionGroupFixture {
	t.Helper()
	f := &versionGroupFixture{
		db:         openTestDB(t),
		shared:     "tag-shared",
		restricted: "tag-restricted-other",
		otherGroup: "group-other",
		v10:        "model-v10",
		v19:        "model-v19",
		v110:       "model-v110",
	}

	specs := []struct {
		id    domain.ModelID
		base  string
		stamp int
	}{
		{f.v10, "Miku Hatsune_1.0", 0},
		{f.v19, "Miku Hatsune_1.9", 1},
		{f.v110, "Miku Hatsune_1.10", 2},
	}
	parsed := modelversion.Parse(modelversion.DefaultPolicy(), specs[0].base)
	f.groupKey, f.title = parsed.GroupKey, parsed.Title

	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: f.otherGroup, Name: "other", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, tg := range []domain.Tag{
			{ID: f.shared, Type: domain.TagCustom, Name: "Shared", Canonical: "shared"},
			{ID: f.restricted, Type: domain.TagCustom, Name: "Restricted", Canonical: "restricted"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Policies().Set(ctx, f.restricted, []domain.GroupID{f.otherGroup}, testNow); err != nil {
			return err
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, s := range specs {
			v := modelversion.Parse(modelversion.DefaultPolicy(), s.base)
			updated := testNow.Add(minutes(s.stamp))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root", RelPath: string(s.id),
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: v.Title, SearchKey: normalizeKey(v.Title),
				State: domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			// 组归属走 ingest 的同一条路径：AssignGroup(groupKey, title, label, sort)。
			if err := tx.Models().AssignGroup(ctx, s.id, v.GroupKey, v.Title, v.VersionLabel, v.VersionSort, updated); err != nil {
				return err
			}
			if _, err := tx.Models().PatchMetadata(ctx, s.id, 1,
				domain.MetadataPatch{AddTags: []domain.TagID{f.shared}}, updated); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("version group fixture: %v", err)
	}
	return f
}

func (f *versionGroupFixture) vis(groups ...domain.GroupID) domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-1",
		Role:         domain.RoleViewer,
		GroupIDs:     groups,
		PolicyEpoch:  3,
		CatalogEpoch: 5,
	}
}

func (f *versionGroupFixture) search(t *testing.T, vis domain.VisibilityFilter, spec domain.SearchSpec) *domain.SearchResult {
	t.Helper()
	var res *domain.SearchResult
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, spec)
		return err
	})
	if err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	return res
}

func (f *versionGroupFixture) versions(t *testing.T, vis domain.VisibilityFilter, id domain.ModelID) []domain.ModelVersion {
	t.Helper()
	var out []domain.ModelVersion
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		out, err = tx.Models().Versions(ctx, vis, id)
		return err
	})
	if err != nil {
		t.Fatalf("Versions(%s): %v", id, err)
	}
	return out
}

// addTags 给版本追加标签（row_version 现读现用，避免猜版本号）。
func (f *versionGroupFixture) addTags(t *testing.T, id domain.ModelID, tags ...domain.TagID) {
	t.Helper()
	var rowVersion int64
	if err := f.db.sql.QueryRow(`SELECT row_version FROM models WHERE id = ?`, id).Scan(&rowVersion); err != nil {
		t.Fatalf("read row_version of %s: %v", id, err)
	}
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, id, rowVersion, domain.MetadataPatch{AddTags: tags}, testNow.Add(time.Hour))
		return err
	})
	if err != nil {
		t.Fatalf("add tags to %s: %v", id, err)
	}
}

// groupRow 是直接读表的组归属快照（组操作没有对外读取端口，只能看行）。
type groupRow struct {
	groupID string
	label   string
	sort    int64
	notes   string
	locked  int
}

func readGroupRow(t *testing.T, db *DB, id domain.ModelID) groupRow {
	t.Helper()
	var (
		row     groupRow
		groupID sql.NullString
	)
	if err := db.sql.QueryRow(
		`SELECT group_id, version_label, version_sort, notes, group_locked FROM models WHERE id = ?`, id).
		Scan(&groupID, &row.label, &row.sort, &row.notes, &row.locked); err != nil {
		t.Fatalf("read group row of %s: %v", id, err)
	}
	row.groupID = groupID.String
	return row
}

// TestSearchCollapsesVersionsOfSameGroup 是收敛的核心用例：同组三版本只出 1 行、
// 代表版本是版本号最高的 1.10（数值排序，不是字符串），版本数 3。
func TestSearchCollapsesVersionsOfSameGroup(t *testing.T) {
	f := newVersionGroupFixture(t)

	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	if len(res.Items) != 1 {
		t.Fatalf("items = %d (%v), want 1 collapsed row per group", len(res.Items), summaryIDs(res.Items))
	}
	item := res.Items[0]
	if item.ID != f.v110 {
		t.Fatalf("representative = %s, want %s (highest version wins)", item.ID, f.v110)
	}
	if item.VersionLabel != "1.10" {
		t.Fatalf("versionLabel = %q, want \"1.10\" (numeric order, not string order)", item.VersionLabel)
	}
	if item.VersionCount != 3 {
		t.Fatalf("versionCount = %d, want 3", item.VersionCount)
	}
	if item.GroupKey != f.groupKey || item.GroupTitle != f.title {
		t.Fatalf("groupKey/groupTitle = %q/%q, want %q/%q", item.GroupKey, item.GroupTitle, f.groupKey, f.title)
	}
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1 (total counts collapsed rows)", res.TotalEstimate)
	}
}

// TestSearchFacetsCountGroupsNotVersions 钉住「分面计数按组」：同一标签挂三个版本，
// 收敛后计数必须是 1，否则列表 1 条、分面 3 个。
func TestSearchFacetsCountGroupsNotVersions(t *testing.T) {
	f := newVersionGroupFixture(t)

	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	if got := facetCount(res.Facets.Custom, f.shared); got != 1 {
		t.Fatalf("shared tag facet = %d, want 1 (per group, not per version)", got)
	}
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1", res.TotalEstimate)
	}

	// 逐版本开关打开时计数随行数走：3 个版本各计一次。
	res = f.search(t, f.vis(), domain.SearchSpec{Limit: 10, Ungrouped: true})
	if got := facetCount(res.Facets.Custom, f.shared); got != 3 {
		t.Fatalf("ungrouped shared tag facet = %d, want 3", got)
	}
}

// TestSearchCollapseHappensAfterACL 钉住「可见性过滤先于收敛」：1.0 挂只允许另一个组的
// 受限标签 → 对无组主体它既不参与代表版本竞选，也不计入 versionCount。
func TestSearchCollapseHappensAfterACL(t *testing.T) {
	f := newVersionGroupFixture(t)
	f.addTags(t, f.v10, f.restricted)

	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	if len(res.Items) != 1 {
		t.Fatalf("items = %d (%v), want 1", len(res.Items), summaryIDs(res.Items))
	}
	if got := res.Items[0].VersionCount; got != 2 {
		t.Fatalf("versionCount = %d, want 2 (the ACL-hidden version must not be counted)", got)
	}
	if res.Items[0].ID != f.v110 {
		t.Fatalf("representative = %s, want %s", res.Items[0].ID, f.v110)
	}
	// 组不因隐藏版本而消失，也不因它扩大可见范围。
	if res.TotalEstimate != 1 {
		t.Fatalf("total = %d, want 1", res.TotalEstimate)
	}

	// 有权限的主体看到 3 个版本（组本身不扩大可见性，只是 ACL 判定按版本进行）。
	res = f.search(t, f.vis(f.otherGroup), domain.SearchSpec{Limit: 10})
	if got := res.Items[0].VersionCount; got != 3 {
		t.Fatalf("versionCount for group-other = %d, want 3", got)
	}
}

// TestSearchUngroupedReturnsEveryVersion 钉住兼容开关：Ungrouped=true 时逐版本返回。
func TestSearchUngroupedReturnsEveryVersion(t *testing.T) {
	f := newVersionGroupFixture(t)

	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10, Ungrouped: true})
	if len(res.Items) != 3 {
		t.Fatalf("items = %d (%v), want 3 (one row per version)", len(res.Items), summaryIDs(res.Items))
	}
	want := []domain.ModelID{f.v110, f.v19, f.v10} // updated_at DESC
	for i := range want {
		if res.Items[i].ID != want[i] {
			t.Fatalf("items = %v, want %v", summaryIDs(res.Items), want)
		}
		// 逐版本模式不做收敛，versionCount 固定 1（每行就是它自己）：
		// 与 MariaDB 的 Ungrouped 快路径同口径（设计稿 §4.4 第 1 条）。
		if res.Items[i].VersionCount != 1 {
			t.Fatalf("versionCount[%d] = %d, want 1 (ungrouped rows are versions themselves)", i, res.Items[i].VersionCount)
		}
	}
	if res.TotalEstimate != 3 {
		t.Fatalf("total = %d, want 3", res.TotalEstimate)
	}
}

// TestAssignGroupRespectsGroupLocked 钉住人工覆盖：group_locked=1 的行只更新版本号；
// 空组键 = 解除归属（group_id/version_label/version_sort 清空，group_locked 不动）。
func TestAssignGroupRespectsGroupLocked(t *testing.T) {
	f := newVersionGroupFixture(t)

	var otherGroup domain.ModelGroupID
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		grp, err := tx.Groups().Ensure(ctx, "kitsune group", "Kitsune", testNow)
		if err != nil {
			return err
		}
		otherGroup = grp.ID
		// 人工并入：locked=true 表示之后 ingest 的自动分组不得改动归属。
		return tx.Groups().AssignMembers(ctx, grp.ID, []domain.ModelID{f.v19}, true, testNow)
	})
	if err != nil {
		t.Fatalf("manual merge: %v", err)
	}

	// 自动分组再跑一遍（不同组键、不同版本号）。
	err = withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, f.v19, "another key", "Another", "2.0", 2_000_000_000_000, testNow.Add(time.Hour))
	})
	if err != nil {
		t.Fatalf("AssignGroup on locked row: %v", err)
	}
	row := readGroupRow(t, f.db, f.v19)
	if row.groupID != string(otherGroup) {
		t.Fatalf("group_id = %q, want the manually assigned %q (group_locked must win)", row.groupID, otherGroup)
	}
	if row.label != "2.0" || row.sort != 2_000_000_000_000 {
		t.Fatalf("version = %q/%d, want 2.0/2e12 (locked rows still track the version)", row.label, row.sort)
	}

	// 未锁定的行照常改组。
	err = withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, f.v10, "another key", "Another", "3.0", 3_000_000_000_000, testNow.Add(time.Hour))
	})
	if err != nil {
		t.Fatalf("AssignGroup on unlocked row: %v", err)
	}
	row = readGroupRow(t, f.db, f.v10)
	if row.groupID == string(otherGroup) || row.groupID == "" {
		t.Fatalf("group_id = %q, want a new group for the unlocked row", row.groupID)
	}
	if row.label != "3.0" {
		t.Fatalf("version_label = %q, want 3.0", row.label)
	}

	// 空组键：解除归属。场景就是"模型改名后版本词元消失"：该行先属于 miku 组、
	// 版本号 1.10，之后必须回到未分组且版本号清空，否则列表会继续显示已经不对的
	// 版本徽标。group_locked 是人工标记，不是归属数据，不在此改动。
	before := readGroupRow(t, f.db, f.v110)
	if before.groupID == "" || before.label == "" {
		t.Fatalf("precondition: %+v should be grouped with a version label", before)
	}
	err = withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, f.v110, "  ", "ignored", "9.9", 9, testNow.Add(time.Hour))
	})
	if err != nil {
		t.Fatalf("AssignGroup with empty key: %v", err)
	}
	after := readGroupRow(t, f.db, f.v110)
	if after.groupID != "" || after.label != "" || after.sort != 0 {
		t.Fatalf("empty group key must detach: before %+v after %+v", before, after)
	}
	if after.locked != before.locked {
		// 注意：这一行本来就是 locked=0（"锁定行 + 空组键"的情形由
		// TestAssignGroupDetachRespectsGroupLocked 覆盖，那里断言三列全不动）。
		t.Fatalf("group_locked must not be touched: before %d after %d", before.locked, after.locked)
	}
	// 列表随之把它当成"自成一组的未分组模型"。
	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	var seen bool
	for _, item := range res.Items {
		if item.ID != f.v110 {
			continue
		}
		seen = true
		if item.GroupKey != "model:"+string(f.v110) || item.VersionLabel != "" || item.VersionCount != 1 {
			t.Fatalf("detached row = %+v, want groupKey=model:%s / empty label / count 1", item, f.v110)
		}
	}
	if !seen {
		t.Fatalf("detached model %s missing from search results", f.v110)
	}
}

// TestAssignGroupRejectsNegativeVersionSort 钉住：负的 versionSort 会让收敛 SQL 的
// 打包键（INT64_MAX - version_sort）溢出（MariaDB 报 ERROR 1690，整条检索失败），
// 因此必须在写库前拒绝，且不得留下空组。
func TestAssignGroupRejectsNegativeVersionSort(t *testing.T) {
	f := newVersionGroupFixture(t)

	before := readGroupRow(t, f.db, f.v19)
	var groupsBefore int
	if err := f.db.sql.QueryRow(`SELECT COUNT(*) FROM model_groups`).Scan(&groupsBefore); err != nil {
		t.Fatalf("count groups: %v", err)
	}

	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, f.v19, "negative sort group", "Negative", "1.0", -1, testNow)
	})
	if err == nil {
		t.Fatal("negative versionSort was accepted")
	}
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want domain.ErrValidation", err)
	}
	var verr *domain.ValidationError
	if !errors.As(err, &verr) || len(verr.Fields) != 1 || verr.Fields[0].Field != "versionSort" {
		t.Fatalf("err = %v, want a versionSort field error", err)
	}

	// 不写库：行不变，也没有留下空组（校验在 Ensure 之前）。
	if after := readGroupRow(t, f.db, f.v19); after != before {
		t.Fatalf("row changed on rejected assign: before %+v after %+v", before, after)
	}
	var groupsAfter int
	if err := f.db.sql.QueryRow(`SELECT COUNT(*) FROM model_groups`).Scan(&groupsAfter); err != nil {
		t.Fatalf("count groups: %v", err)
	}
	if groupsAfter != groupsBefore {
		t.Fatalf("model_groups count %d → %d, want unchanged (validate before Ensure)", groupsBefore, groupsAfter)
	}
}

// TestSearchUngroupedModelGetsSyntheticGroupKey 钉住未分组行的对外约定：
// groupKey 必须是 "model:<id>"、groupTitle 等于 display_name、versionCount = 1。
// 把 modelRowColumns 里的 COALESCE 回退改掉（返回空串）会在这里红。
func TestSearchUngroupedModelGetsSyntheticGroupKey(t *testing.T) {
	db := openTestDB(t)
	const id = domain.ModelID("solo-model")
	seedModel(t, db, id, "Solo Model", domain.ModelPublished)

	vis := domain.VisibilityFilter{UserID: "u", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("items = %v, want the single ungrouped model", summaryIDs(res.Items))
	}
	item := res.Items[0]
	if item.GroupKey != "model:"+string(id) {
		t.Fatalf("groupKey = %q, want %q", item.GroupKey, "model:"+string(id))
	}
	if item.GroupTitle != "Solo Model" {
		t.Fatalf("groupTitle = %q, want display_name %q", item.GroupTitle, "Solo Model")
	}
	if item.VersionLabel != "" || item.VersionCount != 1 {
		t.Fatalf("versionLabel/versionCount = %q/%d, want \"\"/1", item.VersionLabel, item.VersionCount)
	}
}

// TestSearchRepresentativePrefersHighestVersionOverNewest 钉住代表版本的第一级是
// **版本号**，不是更新时间：同组里 1.0 最新、2.0 最旧，代表必须是 2.0。
//
// 这个用例是"对立用例"：把 representativeKey 的第一段（补 version_sort）删掉，
// 实现会退化成"最新更新者当代表"，本用例立刻红。
func TestSearchRepresentativePrefersHighestVersionOverNewest(t *testing.T) {
	db := openTestDB(t)

	const (
		older = 0 // 2.0：版本号更高但更新更早
		newer = 5 // 1.0：版本号更低但更新更晚
	)
	type version struct {
		id    domain.ModelID
		label string
		sort  int64
		stamp int
	}
	versions := []version{
		{"ver-two", "2.0", 2_000_000_000_000, older},
		{"ver-one", "1.0", 1_000_000_000_000, newer},
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, v := range versions {
			updated := testNow.Add(minutes(v.stamp))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(v.id)), RootID: "root", RelPath: string(v.id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: v.id, SourceID: src.ID, DisplayName: "Version Order Model",
				SearchKey: normalizeKey("Version Order Model"),
				State:     domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", v.id)
			}
			if err := tx.Models().AssignGroup(ctx, v.id, "version order", "Version Order Model", v.label, v.sort, updated); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("adversarial fixture: %v", err)
	}

	// 断言种子确实是对立方向：2.0 的 updated_at 必须更早（否则用例失去意义）。
	var two, one int64
	if err := db.sql.QueryRow(`SELECT updated_at FROM models WHERE id = 'ver-two'`).Scan(&two); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	if err := db.sql.QueryRow(`SELECT updated_at FROM models WHERE id = 'ver-one'`).Scan(&one); err != nil {
		t.Fatalf("read updated_at: %v", err)
	}
	if two >= one {
		t.Fatalf("seed is not adversarial: 2.0 updated_at=%d must be < 1.0 updated_at=%d", two, one)
	}

	vis := domain.VisibilityFilter{UserID: "u", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("items = %v, want 1", summaryIDs(res.Items))
	}
	item := res.Items[0]
	if item.VersionLabel != "2.0" {
		t.Fatalf("representative = %s (%s), want 2.0 (highest version wins over newest updated_at)",
			item.ID, item.VersionLabel)
	}
	if item.VersionCount != 2 {
		t.Fatalf("versionCount = %d, want 2", item.VersionCount)
	}
}

// TestVersionsHidesInvisibleVersions 钉住版本列表的两条语义：
// 不可见版本不出现；IsCurrent 只对请求里指定的版本为真。
func TestVersionsHidesInvisibleVersions(t *testing.T) {
	f := newVersionGroupFixture(t)
	f.addTags(t, f.v10, f.restricted)

	got := f.versions(t, f.vis(), f.v19)
	if len(got) != 2 {
		t.Fatalf("versions = %d (%v), want 2 (invisible 1.0 must not appear)", len(got), versionIDs(got))
	}
	if got[0].ModelID != f.v110 || got[0].VersionLabel != "1.10" {
		t.Fatalf("versions[0] = %s/%q, want %s/1.10", got[0].ModelID, got[0].VersionLabel, f.v110)
	}
	if got[1].ModelID != f.v19 || got[1].VersionLabel != "1.9" {
		t.Fatalf("versions[1] = %s/%q, want %s/1.9", got[1].ModelID, got[1].VersionLabel, f.v19)
	}
	for _, v := range got {
		if want := v.ModelID == f.v19; v.IsCurrent != want {
			t.Fatalf("IsCurrent[%s] = %v, want %v", v.ModelID, v.IsCurrent, want)
		}
	}
	// 没有已发布版本 ⇒ 稳定原因码（与列表同口径）。
	if got[0].PreviewUnavailableReason != previewUnavailableReason {
		t.Fatalf("previewUnavailableReason = %q, want %q", got[0].PreviewUnavailableReason, previewUnavailableReason)
	}

	// 有权限的主体看到全部三个版本。
	if got := f.versions(t, f.vis(f.otherGroup), f.v19); len(got) != 3 {
		t.Fatalf("versions for group-other = %d (%v), want 3", len(got), versionIDs(got))
	}

	// 传入不可见的版本：返回空（不泄露存在性；404 由用例层用 Detail 先判定）。
	if got := f.versions(t, f.vis(), f.v10); len(got) != 0 {
		t.Fatalf("versions of an invisible model = %v, want empty", versionIDs(got))
	}
}

// TestPatchMetadataNotesThreeStates 钉住备注的三态：nil 不改 / "" 清空 / 有值写入。
func TestPatchMetadataNotesThreeStates(t *testing.T) {
	f := newVersionGroupFixture(t)

	setNotes := func(expected int64, notes *string) int64 {
		t.Helper()
		var next int64
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			var err error
			next, err = tx.Models().PatchMetadata(ctx, f.v19, expected, domain.MetadataPatch{Notes: notes}, testNow.Add(2*time.Hour))
			return err
		})
		if err != nil {
			t.Fatalf("PatchMetadata(notes=%v): %v", notes, err)
		}
		return next
	}

	// 初始为空。
	if got := readGroupRow(t, f.db, f.v19).notes; got != "" {
		t.Fatalf("initial notes = %q, want empty", got)
	}

	// 有值：写入。
	note := "需要 YSM mod ≥ 2.5"
	version := setNotes(2, &note)
	if got := readGroupRow(t, f.db, f.v19).notes; got != note {
		t.Fatalf("notes = %q, want %q", got, note)
	}
	// nil：不改动（不是清空）。
	version = setNotes(version, nil)
	if got := readGroupRow(t, f.db, f.v19).notes; got != note {
		t.Fatalf("notes after nil = %q, want unchanged %q", got, note)
	}

	// 非 nil 空串：清空。
	empty := ""
	version = setNotes(version, &empty)
	if got := readGroupRow(t, f.db, f.v19).notes; got != "" {
		t.Fatalf("notes after clear = %q, want empty", got)
	}

	// 备注会随列表/版本列表返回（UI 直接渲染）。
	version = setNotes(version, &note)
	res := f.search(t, f.vis(), domain.SearchSpec{Limit: 10})
	if res.Items[0].Notes != "" {
		t.Fatalf("representative notes = %q, want empty (1.10 has no notes)", res.Items[0].Notes)
	}
	for _, v := range f.versions(t, f.vis(), f.v19) {
		if want := v.ModelID == f.v19; (v.Notes == note) != want {
			t.Fatalf("notes[%s] = %q, want %q on %s only", v.ModelID, v.Notes, note, f.v19)
		}
	}
}

// TestSetDownloadEnabled 钉住根级下载开关：风格与 SetFilenameTags 一致（0 行 → ErrNotFound）。
func TestSetDownloadEnabled(t *testing.T) {
	db := openTestDB(t)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", Enabled: true, CreatedAt: testNow})
	}); err != nil {
		t.Fatalf("create root: %v", err)
	}

	// 新建的根默认允许下载（列默认 1 = 不额外限制；总开关仍是全局配置）。
	// Create 有意不写该列——写 domain.Root 的零值会让所有新建根静默关掉下载。
	read := func() domain.Root {
		t.Helper()
		var root *domain.Root
		if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			var err error
			root, err = tx.Roots().Get(ctx, "root")
			return err
		}); err != nil {
			t.Fatalf("get root: %v", err)
		}
		return *root
	}
	if root := read(); !root.DownloadEnabled {
		t.Fatal("new root must default to downloadEnabled=true (column default 1)")
	}

	for _, enabled := range []bool{false, true} {
		want := enabled
		if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			return tx.Roots().SetDownloadEnabled(ctx, "root", want)
		}); err != nil {
			t.Fatalf("SetDownloadEnabled(%v): %v", want, err)
		}
		if got := read().DownloadEnabled; got != want {
			t.Fatalf("DownloadEnabled = %v, want %v", got, want)
		}
	}

	// 不存在 → ErrNotFound。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().SetDownloadEnabled(ctx, "root-missing", false)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing root err = %v, want ErrNotFound", err)
	}
}

// TestGroupRepoEnsureAndMembers 覆盖组仓储的基本语义：Ensure 幂等且不覆盖人工标题、
// Rename 置 manual、Members 不受可见性限制。
func TestGroupRepoEnsureAndMembers(t *testing.T) {
	f := newVersionGroupFixture(t)

	var first, second domain.ModelGroupID
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		grp, err := tx.Groups().Ensure(ctx, f.groupKey, f.title, testNow)
		if err != nil {
			return err
		}
		first = grp.ID
		if grp.GroupKey != f.groupKey || grp.Title != f.title || grp.Manual {
			t.Fatalf("ensured group = %+v", grp)
		}
		if grp.MemberCount != 3 {
			t.Fatalf("memberCount = %d, want 3", grp.MemberCount)
		}
		// 重复 Ensure：同一组、同一 id，且不覆盖标题。
		again, err := tx.Groups().Ensure(ctx, f.groupKey, "ignored title", testNow)
		if err != nil {
			return err
		}
		second = again.ID
		if again.Title != f.title {
			t.Fatalf("Ensure overwrote the title: %q, want %q", again.Title, f.title)
		}
		// 人工改名后 manual=1，自动分组不再覆盖。
		if err := tx.Groups().Rename(ctx, first, "Renamed", testNow); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("group repo: %v", err)
	}
	if first != second {
		t.Fatalf("Ensure is not idempotent: %q vs %q", first, second)
	}

	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		grp, err := tx.Groups().Get(ctx, first)
		if err != nil {
			return err
		}
		if grp.Title != "Renamed" || !grp.Manual {
			t.Fatalf("after rename = %+v, want title Renamed and manual=true", grp)
		}
		again, err := tx.Groups().Ensure(ctx, f.groupKey, "ignored title", testNow)
		if err != nil {
			return err
		}
		if again.Title != "Renamed" || !again.Manual {
			t.Fatalf("Ensure after manual rename = %+v, want the manual title kept", again)
		}
		members, err := tx.Groups().Members(ctx, first)
		if err != nil {
			return err
		}
		if len(members) != 3 {
			t.Fatalf("members = %d, want 3", len(members))
		}
		// 组内顺序：版本号降序（1.10 > 1.9 > 1.0）。
		want := []domain.ModelID{f.v110, f.v19, f.v10}
		for i := range want {
			if members[i].ID != want[i] {
				t.Fatalf("members = %v, want %v (version_sort DESC)", summaryIDs(members), want)
			}
			if members[i].VersionCount != 3 {
				t.Fatalf("member versionCount[%d] = %d, want 3 (admin count is the full member count)",
					i, members[i].VersionCount)
			}
		}
		// 组不存在 → ErrNotFound。
		if _, err := tx.Groups().Get(ctx, "mg_missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing group err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("group repo read: %v", err)
	}
}

// TestMigration0006DefaultsForLegacyRows 钉住迁移对历史数据的影响：老代码只写
// 原有列（不含 group_id/version_label/version_sort/notes/group_locked，也不写
// roots.download_enabled），升级后这些行必须取 DDL 默认值，行为与升级前一致：
// 未分组（groupKey = model:<id>）、无版本号、无备注、可下载。
//
// 与 MariaDB 的 TestMigration0004AppliesToLegacyData 同一目的；SQLite 的迁移版本
// 与正文同事务提交、无法"退回半途"，因此这里用"按旧列清单插入行"重现老库的形状。
func TestMigration0006DefaultsForLegacyRows(t *testing.T) {
	db := openTestDB(t)

	// 按 0006 之前的列清单写入（老二进制会这么写）。
	if _, err := db.sql.Exec(
		`INSERT INTO roots (id, path, label, enabled, created_at) VALUES ('root-legacy', '/legacy', '', 1, 1)`); err != nil {
		t.Fatalf("insert legacy root: %v", err)
	}
	if _, err := db.sql.Exec(
		`INSERT INTO sources (id, root_id, rel_path, file_kind, status, generation, scan_generation, created_at, updated_at)
		 VALUES ('src-legacy', 'root-legacy', 'legacy', 'dir', 'active', 1, 1, 1, 1)`); err != nil {
		t.Fatalf("insert legacy source: %v", err)
	}
	if _, err := db.sql.Exec(
		`INSERT INTO models (id, source_id, display_name, search_key, state, row_version, created_at, updated_at)
		 VALUES ('mdl-legacy', 'src-legacy', 'Legacy Model', 'legacy model', 'published', 1, 1, 1)`); err != nil {
		t.Fatalf("insert legacy model: %v", err)
	}

	row := readGroupRow(t, db, "mdl-legacy")
	if row.groupID != "" || row.label != "" || row.sort != 0 || row.notes != "" || row.locked != 0 {
		t.Fatalf("legacy row defaults = %+v, want ungrouped / no version / no notes / unlocked", row)
	}

	// 读路径把老行当成"自成一组的未分组模型"，且根默认允许下载。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-legacy")
		if err != nil {
			return err
		}
		if !root.DownloadEnabled {
			t.Fatal("legacy root must default to downloadEnabled=true")
		}
		vis := domain.VisibilityFilter{UserID: "u", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
		res, err := tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
		if err != nil {
			return err
		}
		if len(res.Items) != 1 {
			return fmt.Errorf("items = %v, want the legacy model once", summaryIDs(res.Items))
		}
		item := res.Items[0]
		if item.GroupKey != "model:mdl-legacy" || item.VersionLabel != "" || item.VersionCount != 1 {
			return fmt.Errorf("legacy row in list = %+v, want model:mdl-legacy / empty label / count 1", item)
		}
		return nil
	}); err != nil {
		t.Fatalf("read path over legacy data: %v", err)
	}
}

// TestAssignGroupDetachRespectsGroupLocked 钉住「空组键不得抹掉人工并入」。
//
// 人工并入（AssignMembers(..., locked=true)）是人的决定，不能被一次自动重扫撤销。
// 若锁定的行也被解除，会出现两个坏状态：
//  1. 人工合并被静默撤销；
//  2. "锁定但未分组、却带版本徽标"的怪行——下次带非空组键时 CASE 会保住 NULL 的
//     group_id，却把 version_label 写进去。
//
// 同时钉住 0 行命中的分类：被锁定 → 无操作且 nil；行不存在 → ErrNotFound。
// 与 MariaDB 的 TestAssignGroupDetachRespectsGroupLocked 是同一组断言（方言不同、语义相同）。
func TestAssignGroupDetachRespectsGroupLocked(t *testing.T) {
	db := openTestDB(t)

	const (
		locked   = domain.ModelID("detach-locked")
		unlocked = domain.ModelID("detach-unlocked")
		top      = domain.ModelID("detach-top")
		groupKey = "detach model"
	)

	// 三行同组：locked/unlocked 是 1.0，top 是 2.0（保证组内还有别的代表版本）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		seed := func(id domain.ModelID, label string, sort int64, stamp int) error {
			updated := testNow.Add(minutes(stamp))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: "Detach Model", SearchKey: normalizeKey("Detach Model"),
				State: domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", id)
			}
			return tx.Models().AssignGroup(ctx, id, groupKey, "Detach Model", label, sort, updated)
		}
		if err := seed(locked, "1.0", 1_000_000_000_000, 0); err != nil {
			return err
		}
		if err := seed(unlocked, "1.0", 1_000_000_000_000, 1); err != nil {
			return err
		}
		if err := seed(top, "2.0", 2_000_000_000_000, 2); err != nil {
			return err
		}
		// 人工并入：把 locked 标记为人工归属（与 AssignMembers 同一条路径）。
		grp, err := tx.Groups().Ensure(ctx, groupKey, "Detach Model", testNow)
		if err != nil {
			return err
		}
		return tx.Groups().AssignMembers(ctx, grp.ID, []domain.ModelID{locked}, true, testNow)
	}); err != nil {
		t.Fatalf("detach fixture: %v", err)
	}

	before := readGroupRow(t, db, locked)
	if before.groupID == "" || before.locked != 1 || before.label != "1.0" {
		t.Fatalf("precondition: %+v should be a locked member with label 1.0", before)
	}

	// 锁定行 + 空组键：三列全不动（无操作，不是错误）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, locked, "   ", "ignored", "", 0, testNow.Add(time.Hour))
	}); err != nil {
		t.Fatalf("AssignGroup(empty key) on locked row: %v", err)
	}
	afterLocked := readGroupRow(t, db, locked)
	if afterLocked != before {
		t.Fatalf("locked row changed on empty group key: before %+v after %+v", before, afterLocked)
	}

	// 未锁定行 + 空组键：照旧解除归属。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, unlocked, "", "ignored", "", 0, testNow.Add(time.Hour))
	}); err != nil {
		t.Fatalf("AssignGroup(empty key) on unlocked row: %v", err)
	}
	afterUnlocked := readGroupRow(t, db, unlocked)
	if afterUnlocked.groupID != "" || afterUnlocked.label != "" || afterUnlocked.sort != 0 {
		t.Fatalf("unlocked row should detach: before 1.0/in-group after %+v", afterUnlocked)
	}
	if afterUnlocked.locked != 0 {
		t.Fatalf("group_locked = %d, want 0 (unlocked row must stay unlocked)", afterUnlocked.locked)
	}

	// 列表口径：锁定的行仍属于原组、仍显示原版本号；组内因此是 2 个可见版本。
	vis := domain.VisibilityFilter{UserID: "u", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
	var res *domain.SearchResult
	var versions []domain.ModelVersion
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		if res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10}); err != nil {
			return err
		}
		versions, err = tx.Models().Versions(ctx, vis, top)
		return err
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	// 未分组的那一行自成一组，所以列表是 2 行：原组（代表 2.0）+ unlocked 自己。
	if len(res.Items) != 2 {
		t.Fatalf("items = %v, want 2 (the group + the detached row)", summaryIDs(res.Items))
	}
	for _, item := range res.Items {
		switch item.ID {
		case top:
			if item.VersionCount != 2 {
				t.Fatalf("group versionCount = %d, want 2 (locked + top; the detached row left)", item.VersionCount)
			}
		case unlocked:
			if item.GroupKey != "model:"+string(unlocked) {
				t.Fatalf("detached groupKey = %q, want model:%s", item.GroupKey, unlocked)
			}
		default:
			t.Fatalf("unexpected item %s at top level (locked row must stay inside the group)", item.ID)
		}
	}
	if len(versions) != 2 {
		t.Fatalf("versions = %v, want 2 (locked row still a member with label 1.0)", versionIDs(versions))
	}
	for _, v := range versions {
		if v.ModelID == locked && v.VersionLabel != "1.0" {
			t.Fatalf("locked member label = %q, want 1.0", v.VersionLabel)
		}
	}

	// 不存在的模型：ErrNotFound（与"被锁定"区分开）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "detach-missing", "", "", "", 0, testNow)
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model err = %v, want ErrNotFound", err)
	}
}

// TestSearchRepresentativeBreaksTiesLikeTheADR 钉住代表版本的**第 2/3 级**：
// 版本号相同 → 取 updated_at 更新者；再相同 → 取 id 最小者。
//
// 与 MariaDB 的同名用例一致。变异自检：把打包键换成裸 `v.id`（只按 MIN(id)），
// 代表会退化成 tie-0-old（更新更早），本用例立刻红。
func TestSearchRepresentativeBreaksTiesLikeTheADR(t *testing.T) {
	db := openTestDB(t)
	const versionSort = int64(1_000_000_000_000) // 都是 1.0

	specs := []struct {
		id     domain.ModelID
		stamp  int
		expect bool
	}{
		{"tie-0-old", 0, false},
		{"tie-1-new-a", 1, true},
		{"tie-2-new-b", 1, false},
	}
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, s := range specs {
			updated := testNow.Add(minutes(s.stamp))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root", RelPath: string(s.id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: "Tie Model", SearchKey: normalizeKey("Tie Model"),
				State: domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			if err := tx.Models().AssignGroup(ctx, s.id, "tie model", "Tie Model", "1.0", versionSort, updated); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tie fixture: %v", err)
	}

	vis := domain.VisibilityFilter{UserID: "user-1", Role: domain.RoleViewer, PolicyEpoch: 3, CatalogEpoch: 5}
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("items = %v, want exactly one representative", summaryIDs(res.Items))
	}
	item := res.Items[0]
	if item.VersionCount != 3 {
		t.Fatalf("versionCount = %d, want 3", item.VersionCount)
	}
	for _, s := range specs {
		if s.expect && item.ID != s.id {
			t.Fatalf("representative = %s, want %s (max version_sort, then newest updated_at, then smallest id)",
				item.ID, s.id)
		}
		if !s.expect && item.ID == s.id {
			t.Fatalf("representative = %s, want tie-1-new-a", item.ID)
		}
	}
}

// TestAssignGroupLockedSkipsGroupCreation 钉住「锁定行不产生任何自动组」。
//
// 背景（T5 的历史回填暴露的坏状态）：Ensure 若在写归属前无条件执行，而 group_id 由
// `CASE WHEN group_locked = 1` 保住，回填/重扫就会给每个锁定模型留下一个**0 成员的自动组**：
// 组表被垃圾灌满、管理端组列表出现空条目。锁定的语义恰恰是"别自动动它"，
// 所以锁定行必须在 Ensure **之前**早退。
//
// 三条断言对应裁决的三步：锁定行不建组、未锁定行照常建组、缺行 ErrNotFound。
func TestAssignGroupLockedSkipsGroupCreation(t *testing.T) {
	db := openTestDB(t)

	const (
		locked   = domain.ModelID("skip-locked")
		unlocked = domain.ModelID("skip-unlocked")
	)
	countGroups := func() int {
		t.Helper()
		var n int
		if err := db.sql.QueryRow(`SELECT COUNT(*) FROM model_groups`).Scan(&n); err != nil {
			t.Fatalf("count model_groups: %v", err)
		}
		return n
	}

	var homeID domain.ModelGroupID
	// 两个模型先归到同一个"原组"，然后把 locked 标成人工归属（locked=1）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for i, id := range []domain.ModelID{locked, unlocked} {
			updated := testNow.Add(minutes(i))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: "Home Model", SearchKey: normalizeKey("Home Model"),
				State: domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", id)
			}
			if err := tx.Models().AssignGroup(ctx, id, "home group", "Home", "1.0", 1_000_000_000_000, updated); err != nil {
				return err
			}
		}
		grp, err := tx.Groups().Ensure(ctx, "home group", "Home", testNow)
		if err != nil {
			return err
		}
		homeID = grp.ID
		return tx.Groups().AssignMembers(ctx, grp.ID, []domain.ModelID{locked}, true, testNow)
	}); err != nil {
		t.Fatalf("fixture: %v", err)
	}

	before := readGroupRow(t, db, locked)
	if before.groupID != string(homeID) || before.locked != 1 || before.label != "1.0" {
		t.Fatalf("precondition: %+v should be a locked member of %s with label 1.0", before, homeID)
	}
	groupsBefore := countGroups()
	if groupsBefore != 1 {
		t.Fatalf("model_groups = %d, want 1 before the re-scan", groupsBefore)
	}

	// 1) 锁定行 + **非空**新组键：只更新版本号，不建组、不改归属。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, locked, "auto group", "Auto", "2.0", 2_000_000_000_000,
			testNow.Add(time.Hour))
	}); err != nil {
		t.Fatalf("AssignGroup(non-empty key) on locked row: %v", err)
	}
	if got := countGroups(); got != groupsBefore {
		t.Fatalf("model_groups %d → %d after assigning a locked row: 锁定行不得产生自动组", groupsBefore, got)
	}
	afterLocked := readGroupRow(t, db, locked)
	if afterLocked.groupID != string(homeID) {
		t.Fatalf("group_id = %q, want the manual %q (locked row must keep its group)", afterLocked.groupID, homeID)
	}
	if afterLocked.label != "2.0" || afterLocked.sort != 2_000_000_000_000 {
		t.Fatalf("version = %q/%d, want 2.0/2e12 (locked rows still track the version)",
			afterLocked.label, afterLocked.sort)
	}
	if afterLocked.locked != 1 {
		t.Fatalf("group_locked = %d, want 1", afterLocked.locked)
	}

	// 锁定行 + **相同**版本号重扫：必须幂等成功。0 行的 RowsAffected 判定不能把
	// "没有变化"误判成"行不存在"——T5 的回填会重复跑同一批。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, locked, "auto group", "Auto", "2.0", 2_000_000_000_000,
			testNow.Add(2*time.Hour))
	}); err != nil {
		t.Fatalf("idempotent re-scan of a locked row: %v", err)
	}
	if got := countGroups(); got != groupsBefore {
		t.Fatalf("model_groups = %d, want %d after an idempotent re-scan", got, groupsBefore)
	}

	// 2) 未锁定行 + 同一个新组键：正常建组并改归属（证明早退只作用于锁定行）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, unlocked, "auto group", "Auto", "2.0", 2_000_000_000_000,
			testNow.Add(time.Hour))
	}); err != nil {
		t.Fatalf("AssignGroup(non-empty key) on unlocked row: %v", err)
	}
	if got := countGroups(); got != groupsBefore+1 {
		t.Fatalf("model_groups = %d, want %d (unlocked row must create/reuse the group)", got, groupsBefore+1)
	}
	afterUnlocked := readGroupRow(t, db, unlocked)
	if afterUnlocked.groupID == string(homeID) || afterUnlocked.groupID == "" {
		t.Fatalf("group_id = %q, want the new auto group", afterUnlocked.groupID)
	}
	if afterUnlocked.label != "2.0" {
		t.Fatalf("version_label = %q, want 2.0", afterUnlocked.label)
	}

	// 3) 缺行：ErrNotFound（且不留下任何组）。
	groupsNow := countGroups()
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "skip-missing", "auto group 2", "Auto2", "1.0", 1_000_000_000_000, testNow)
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model err = %v, want ErrNotFound", err)
	}
	if got := countGroups(); got != groupsNow {
		t.Fatalf("model_groups = %d, want %d (missing model must not create a group)", got, groupsNow)
	}

	// 判定顺序与 MariaDB 一致：`读 group_locked` 在 `versionSort < 0` 之前，
	// 所以"缺行 + 负排序键"报 ErrNotFound 而不是校验错误。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "skip-missing", "k", "K", "1.0", -1, testNow)
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model with negative sort err = %v, want ErrNotFound（缺少行先于排序键校验）", err)
	}
	// 已有行 + 负排序键仍然是校验错误（锁定与否都一样：version_sort 参与收敛）。
	lockedRow := readGroupRow(t, db, locked)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, locked, "k", "K", "1.0", -1, testNow)
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("locked model with negative sort err = %v, want domain.ErrValidation", err)
	}
	if after := readGroupRow(t, db, locked); after != lockedRow {
		t.Fatalf("rejected negative sort changed the locked row: before %+v after %+v", lockedRow, after)
	}
}

// versionIDs 取出 ModelVersion 的 model id 列表（断言失败信息用）。
func versionIDs(vs []domain.ModelVersion) []domain.ModelID {
	out := make([]domain.ModelID, len(vs))
	for i, v := range vs {
		out[i] = v.ModelID
	}
	return out
}

// TestGroupListHidesEmptyGroups 钉住 List 的"空组不可见"口径：
//   - 0 成员的组不出现在 List 里（管理端列表不该被拆分后的空壳灌满）；
//   - 行**仍在库里**：Get 仍能取到它（本版没有删除组的命令，"它还在"由 Get 证明）；
//   - 有成员的组照常出现在列表里。
//
// 与 internal/persistence/mariadb/groups_test.go 的同名用例逐条等价：两侧口径必须一致，
// 否则同一份数据在迁移前后管理端会看到不同的组数。
func TestGroupListHidesEmptyGroups(t *testing.T) {
	f := newVersionGroupFixture(t)

	var fullID, emptyID domain.ModelGroupID
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		full, err := tx.Groups().Ensure(ctx, f.groupKey, f.title, testNow)
		if err != nil {
			return err
		}
		fullID = full.ID
		empty, err := tx.Groups().Ensure(ctx, "empty group", "Empty", testNow)
		if err != nil {
			return err
		}
		emptyID = empty.ID
		return nil
	}); err != nil {
		t.Fatalf("ensure groups: %v", err)
	}

	listIDs := func() []domain.ModelGroupID {
		t.Helper()
		var out []domain.ModelGroupID
		if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			groups, err := tx.Groups().List(ctx)
			if err != nil {
				return err
			}
			for _, g := range groups {
				out = append(out, g.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("List: %v", err)
		}
		return out
	}

	// 1) 空组不在列表里；有 3 个成员的组在。
	ids := listIDs()
	if len(ids) != 1 || ids[0] != fullID {
		t.Fatalf("List = %v, want 只有有成员的组 %q（空组 %q 不得出现）", ids, fullID, emptyID)
	}

	// 2) 行没被删：Get 仍可取到，且口径是全量成员数 0。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		got, err := tx.Groups().Get(ctx, emptyID)
		if err != nil {
			return err
		}
		if got.MemberCount != 0 || got.Title != "Empty" {
			t.Fatalf("Get(空组) = %+v, want 标题 Empty / MemberCount 0", got)
		}
		return nil
	}); err != nil {
		t.Fatalf("Get(empty group): %v", err)
	}

	// 3) 把满组的成员全部解除归属（= 全部拆走）：它也随之从列表消失，但 Get 仍可取到。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		for _, id := range []domain.ModelID{f.v10, f.v19, f.v110} {
			if err := tx.Models().AssignGroup(ctx, id, "", "", "", 0, testNow.Add(time.Hour)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("detach all members: %v", err)
	}
	if ids := listIDs(); len(ids) != 0 {
		t.Fatalf("List = %v, want 空（两个组都没有成员了）", ids)
	}
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		got, err := tx.Groups().Get(ctx, fullID)
		if err != nil {
			return err
		}
		if got.MemberCount != 0 {
			t.Fatalf("Get(拆空的组).MemberCount = %d, want 0（行仍在库里）", got.MemberCount)
		}
		return nil
	}); err != nil {
		t.Fatalf("Get(drained group): %v", err)
	}
}
