package mariadb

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

// 本文件是「版本组」语义的 MariaDB 侧用例（ADR 0003、设计稿 §3/§4）。
//
// 与 internal/persistence/sqlite/groups_test.go 是**同一组断言**：两个适配器必须
// 逐条等价（tests/parity 做逐字段比对，这里做单后端的行为钉住，便于定位是谁错了）。
// 断言集必须两侧同步：只在一侧新增断言，等价性就退化成口号——锁定行的两条断言
// （同值重扫幂等、缺行+负排序键的判定顺序）此前只在 SQLite 侧，本文件已补回。
// 两边的 SQL 方言差异只在拼接/补零/哈希写法（MariaDB 用 CONCAT 与 SHA2，SQLite 用
// `||` 与 `printf`），占位符两边都是 `?`；语义必须一致。
//
// versionGroupFixture 是版本组测试的共用数据（ADR 0003）：
//
//	同组三个版本：Miku Hatsune_1.0 / _1.9 / _1.10（全部 published）
//	组键与版本号一律由 modelversion.Parse 产出：适配器不自己解释版本号，
//	否则"同一个文件在不同入口算出不同的组键"。
//	标签：shared 挂三版本（分面计数用）；restricted 只允许 group-other。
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
		// 逐版本模式不计算窗口收敛，versionCount 固定 1（每行就是它自己）。
		// 需要"共 N 个版本"的调用方应使用默认的收敛模式。
		if res.Items[i].VersionCount != 1 {
			t.Fatalf("versionCount[%d] = %d, want 1 (ungrouped rows are versions themselves)", i, res.Items[i].VersionCount)
		}
	}
	if res.TotalEstimate != 3 {
		t.Fatalf("total = %d, want 3", res.TotalEstimate)
	}
}

// TestAssignGroupRespectsGroupLocked 钉住人工覆盖：group_locked=1 的行只更新版本号。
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

	// 空组键：解除归属（fix round 2 / m7）。场景就是"模型改名后版本词元消失"：
	// 该行先属于 miku 组、版本号 1.10，之后必须回到未分组且版本号清空，
	// 否则列表会继续显示已经不对的版本徽标。group_locked 是人工标记，不在此改动。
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

// TestAssignGroupRejectsNegativeVersionSort 钉住 m6：负的 versionSort 会让收敛 SQL 的
// 打包键（INT64_MAX - version_sort）溢出，MariaDB 报 ERROR 1690 并使整条检索失败，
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

// TestSearchUngroupedModelGetsSyntheticGroupKey 钉住 m10：未分组模型的 groupKey 必须是
// 非空的 "model:<id>"、groupTitle 等于 display_name、versionCount = 1。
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

// TestSearchRepresentativePrefersHighestVersionOverNewest 钉住 I2：代表版本的第一级是
// **版本号**，不是更新时间。同组里 1.0 最新、2.0 最旧，代表必须是 2.0。
//
// 这个用例是"对立用例"：把 representativeKey 的第一段（补 version_sort）删掉，
// 实现会退化成"最新更新者当代表"，本用例立刻红（自检输出见报告 §Fix round 2）。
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
		// 断言种子数据确实是对立方向：2.0 的 updated_at 必须更早。
		// 必须经事务内的 querier 读（另一个连接看不到未提交的行）。
		q, err := querierOf(tx)
		if err != nil {
			return err
		}
		var two, one int64
		if err := q.QueryRowContext(ctx, `SELECT updated_at FROM models WHERE id = 'ver-two'`).Scan(&two); err != nil {
			return err
		}
		if err := q.QueryRowContext(ctx, `SELECT updated_at FROM models WHERE id = 'ver-one'`).Scan(&one); err != nil {
			return err
		}
		if two >= one {
			return fmt.Errorf("seed is not adversarial: 2.0 updated_at=%d must be < 1.0 updated_at=%d", two, one)
		}
		return nil
	}); err != nil {
		t.Fatalf("adversarial fixture: %v", err)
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

	// nil：不改动（不是清空）。
	note := "需要 YSM mod ≥ 2.5"
	version := setNotes(2, &note)
	if got := readGroupRow(t, f.db, f.v19).notes; got != note {
		t.Fatalf("notes = %q, want %q", got, note)
	}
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

	// 同值 UPDATE 仍算匹配（ClientFoundRows），不存在才是 ErrNotFound。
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
			t.Fatalf("Ensure overwrote title with %q", again.Title)
		}
		if err := tx.Groups().Rename(ctx, first, "Miku 全部版本", testNow); err != nil {
			return err
		}
		grp, err = tx.Groups().Get(ctx, first)
		if err != nil {
			return err
		}
		if grp.Title != "Miku 全部版本" || !grp.Manual {
			t.Fatalf("renamed group = %+v", grp)
		}
		// 人工改名后再 Ensure（自动分组路径）不得覆盖。
		if _, err := tx.Groups().Ensure(ctx, f.groupKey, "auto title", testNow); err != nil {
			return err
		}
		grp, err = tx.Groups().Get(ctx, first)
		if err != nil {
			return err
		}
		if grp.Title != "Miku 全部版本" || !grp.Manual {
			t.Fatalf("Ensure after rename clobbered manual title: %+v", grp)
		}
		members, err := tx.Groups().Members(ctx, first)
		if err != nil {
			return err
		}
		if len(members) != 3 {
			t.Fatalf("members = %d, want 3", len(members))
		}
		if members[0].VersionLabel != "1.10" || members[0].VersionCount != 3 {
			t.Fatalf("members[0] = %+v, want 1.10 with count 3", members[0])
		}
		list, err := tx.Groups().List(ctx)
		if err != nil {
			return err
		}
		if len(list) != 1 || list[0].ID != first {
			t.Fatalf("groups = %+v, want exactly the one ensured group", list)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("group repo: %v", err)
	}
	if first != second {
		t.Fatalf("Ensure is not idempotent: %q vs %q", first, second)
	}

	// 不存在的组：Get / Rename 都是 ErrNotFound。
	err = withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Groups().Get(ctx, "mg-missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
		}
		if err := tx.Groups().Rename(ctx, "mg-missing", "x", testNow); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("Rename(missing) err = %v, want ErrNotFound", err)
		}
		// 把模型并入不存在的组：ErrNotFound（不写悬空 group_id）。
		return nil
	})
	if err != nil {
		t.Fatalf("missing group checks: %v", err)
	}
	err = withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Groups().AssignMembers(ctx, "mg-missing", []domain.ModelID{f.v19}, true, testNow)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("AssignMembers(missing group) err = %v, want ErrNotFound", err)
	}
}

// TestMigration0004AppliesToLegacyData 钉住「迁移能作用在已有数据的旧库上」：
// 把已建好的库退回 0004 之前（删表/删列/删版本记录），塞一行旧数据，再 Open。
func TestMigration0004AppliesToLegacyData(t *testing.T) {
	dsn, _, _ := openRawTestDB(t)
	ctx := context.Background()

	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if _, err := db.sql.ExecContext(ctx,
		`INSERT INTO roots (id, path, label, enabled, trusted, filename_tags, created_at)
		 VALUES ('legacy-root', '/legacy', 'legacy', 1, 0, 0, ?)`, micro(testNow)); err != nil {
		t.Fatalf("seed legacy root: %v", err)
	}
	if _, err := db.sql.ExecContext(ctx,
		`INSERT INTO sources (id, root_id, rel_path, file_kind, size_bytes, mtime_ns, content_digest,
		                      generation, status, scan_generation, created_at, updated_at)
		 VALUES ('legacy-src', 'legacy-root', 'legacy.ysm', 'file', 0, 0, '', 1, 'active', 1, ?, ?)`,
		micro(testNow), micro(testNow)); err != nil {
		t.Fatalf("seed legacy source: %v", err)
	}
	if _, err := db.sql.ExecContext(ctx,
		`INSERT INTO models (id, source_id, display_name, search_key, state,
		                     published_revision_id, candidate_revision_id, row_version, created_at, updated_at)
		 VALUES ('legacy-model', 'legacy-src', 'Legacy', 'legacy', 'published', NULL, NULL, 1, ?, ?)`,
		micro(testNow), micro(testNow)); err != nil {
		t.Fatalf("seed legacy model: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 退回 0004 之前：删掉新增的表/列/索引/外键，并删掉版本记录。
	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("reopen before rollback: %v", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE models DROP FOREIGN KEY IF EXISTS fk_models_group`,
		`ALTER TABLE models DROP INDEX IF EXISTS idx_models_group_version`,
		`ALTER TABLE models DROP COLUMN group_id, DROP COLUMN version_label, DROP COLUMN version_sort,
		     DROP COLUMN notes, DROP COLUMN group_locked`,
		`DROP TABLE IF EXISTS model_groups`,
		`ALTER TABLE roots DROP COLUMN download_enabled`,
		`DELETE FROM schema_migrations WHERE version = 4`,
	} {
		if _, err := db.sql.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("roll back 0004 (%s): %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close after rollback: %v", err)
	}

	// 重新 Open：0004 必须重放到**已有数据**的库上，并给旧行补上列默认值。
	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("Open after rollback (migration must apply to a populated db): %v", err)
	}
	defer db.Close()

	var downloadEnabled int
	if err := db.sql.QueryRowContext(ctx,
		`SELECT download_enabled FROM roots WHERE id = 'legacy-root'`).Scan(&downloadEnabled); err != nil {
		t.Fatalf("read legacy root download_enabled: %v", err)
	}
	if downloadEnabled != 1 {
		t.Fatalf("legacy root download_enabled = %d, want 1 (column default must backfill old rows)", downloadEnabled)
	}

	var (
		label   string
		sortKey int64
		notes   string
		locked  int
		groupID sql.NullString
	)
	if err := db.sql.QueryRowContext(ctx,
		`SELECT version_label, version_sort, notes, group_locked, group_id FROM models WHERE id = 'legacy-model'`).
		Scan(&label, &sortKey, &notes, &locked, &groupID); err != nil {
		t.Fatalf("read legacy model: %v", err)
	}
	if label != "" || sortKey != 0 || notes != "" || locked != 0 {
		t.Fatalf("legacy model defaults = %q/%d/%q/%d, want \"\"/0/\"\"/0", label, sortKey, notes, locked)
	}
	if groupID.Valid {
		t.Fatalf("legacy model group_id = %q, want NULL (backfill 之前是未分组)", groupID.String)
	}

	// 迁移记录不得重复应用。
	var applied int
	if err := db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 4`).Scan(&applied); err != nil {
		t.Fatalf("count migration 4: %v", err)
	}
	if applied != 1 {
		t.Fatalf("schema_migrations rows for version 4 = %d, want 1", applied)
	}

	// 再开一次：仍然只有一条记录（重开库不重复应用）。
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("third Open: %v", err)
	}
	if err := db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = 4`).Scan(&applied); err != nil {
		t.Fatalf("count migration 4 after reopen: %v", err)
	}
	if applied != 1 {
		t.Fatalf("schema_migrations rows for version 4 after reopen = %d, want 1", applied)
	}
}

func versionIDs(vs []domain.ModelVersion) []domain.ModelID {
	out := make([]domain.ModelID, len(vs))
	for i, v := range vs {
		out[i] = v.ModelID
	}
	return out
}

// TestSearchRepresentativeBreaksTiesLikeTheADR 钉住「代表版本」的三级排序
// （ADR 0003 §3：版本号最高 → 同版本取 updated_at 最新 → 再同时取 id 最小）。
//
// 这是聚合收敛（MIN(打包键)）与窗口版语义等价的关键：只看版本号、或只按 id 定胜负的
// 实现都会在这里红。三个版本的版本号与 version_sort 完全相同，只有时间与 id 不同：
//
//	id         updated_at   期望
//	tie-0-old    T+0          否（更新更早，尽管 id 最小）
//	tie-2-new-b  T+1          否（与 tie-1-new-a 同时间，但 id 更大）
//	tie-1-new-a  T+1          是（同版本号、同时间 → id 最小）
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
			t.Fatalf("representative = %s, want %s", item.ID, "tie-1-new-a")
		}
	}
}

// TestAssignGroupDetachRespectsGroupLocked 钉住 fix round 3：空组键的"解除归属"只对
// **未锁定**的行生效。锁定的行是人工并入的结果，自动重扫不得抹掉；否则会出现
// "锁定但未分组、却带版本徽标"的怪行（下次非空组键时 CASE 保持 group_id=NULL，
// 却把 version_label 写进去）。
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

	// 列表口径：锁定的行仍属于原组、仍显示原版本号；unlocked 已解除归属、自成一组，
	// 所以原组内是 **2** 个可见版本（locked + top），不是 3 个。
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

// TestAssignGroupLockedModelCreatesNoGroup 钉住 fix round 4：锁定行**不产生任何自动组**。
// 否则 T5 的回填/ingest 会给人工并入的模型留下 0 成员的自动组（组列表里出现没人用的组）。
func TestAssignGroupLockedModelCreatesNoGroup(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	const (
		lockedModel = domain.ModelID("no-orphan-locked")
		freeModel   = domain.ModelID("no-orphan-free")
		manualGroup = "manual group"
	)
	seed := func(id domain.ModelID, stamp int) error {
		return withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil &&
				!isDuplicateKey(err) {
				return err
			}
			updated := testNow.Add(minutes(stamp))
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: "No Orphan", SearchKey: normalizeKey("No Orphan"),
				State: domain.ModelPublished, CreatedAt: updated, UpdatedAt: updated,
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", id)
			}
			return nil
		})
	}
	if err := seed(lockedModel, 0); err != nil {
		t.Fatalf("seed locked model: %v", err)
	}
	if err := seed(freeModel, 1); err != nil {
		t.Fatalf("seed free model: %v", err)
	}

	// 人工并入：lockedModel → manualGroup，locked=true。
	var manualGroupID domain.ModelGroupID
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		grp, err := tx.Groups().Ensure(ctx, manualGroup, "Manual Group", testNow)
		if err != nil {
			return err
		}
		manualGroupID = grp.ID
		return tx.Groups().AssignMembers(ctx, grp.ID, []domain.ModelID{lockedModel}, true, testNow)
	}); err != nil {
		t.Fatalf("manual merge: %v", err)
	}

	countGroups := func() int {
		t.Helper()
		var n int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_groups`).Scan(&n); err != nil {
			t.Fatalf("count groups: %v", err)
		}
		return n
	}
	before := countGroups()
	if before != 1 {
		t.Fatalf("model_groups = %d, want 1 (only the manual group)", before)
	}

	// ① 锁定模型 + 非空组键：不建组、不动 group_id、只更新版本号。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, lockedModel, "auto key that should never exist", "Auto",
			"3.0", 3_000_000_000_000, testNow.Add(time.Hour))
	}); err != nil {
		t.Fatalf("AssignGroup on locked model: %v", err)
	}
	if after := countGroups(); after != before {
		t.Fatalf("model_groups %d → %d, want unchanged (locked rows must not create auto groups)", before, after)
	}
	lockedRow := readGroupRow(t, db, lockedModel)
	if lockedRow.groupID != string(manualGroupID) {
		t.Fatalf("group_id = %q, want the manual %q", lockedRow.groupID, manualGroupID)
	}
	if lockedRow.label != "3.0" || lockedRow.sort != 3_000_000_000_000 {
		t.Fatalf("version = %q/%d, want 3.0/3e12 (locked rows still track the version)", lockedRow.label, lockedRow.sort)
	}
	// ①b 锁定行 + **相同**版本号重扫：必须幂等成功（与 SQLite 侧同一条断言）。
	// 这一支就是 ClientFoundRows 真正起作用的地方：锁定分支是"只写版本号"的同值 UPDATE，
	// 若驱动把"匹配但值没变"算成 0 行，回填重复扫同一批就会拿到假的 ErrNotFound。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, lockedModel, "auto key that should never exist", "Auto",
			"3.0", 3_000_000_000_000, testNow.Add(2*time.Hour))
	}); err != nil {
		t.Fatalf("idempotent re-scan of a locked row: %v", err)
	}
	if after := countGroups(); after != before {
		t.Fatalf("model_groups = %d, want %d after an idempotent re-scan (不得因为同值 UPDATE 建组)", after, before)
	}
	if again := readGroupRow(t, db, lockedModel); again != lockedRow {
		t.Fatalf("idempotent re-scan changed the locked row: before %+v after %+v", lockedRow, again)
	}
	// 没有任何 0 成员的组（这正是本轮要消除的脏数据）。
	var orphans int
	if err := db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM model_groups g
		  WHERE NOT EXISTS (SELECT 1 FROM models m WHERE m.group_id = g.id)`).Scan(&orphans); err != nil {
		t.Fatalf("orphan probe: %v", err)
	}
	if orphans != 0 {
		t.Fatalf("orphan (memberless) groups = %d, want 0", orphans)
	}

	// ② 未锁定模型 + 新组键：正常建组（回归保护）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Groups().Ensure(ctx, manualGroup, "Manual Group", testNow); err != nil {
			return err
		}
		return tx.Models().AssignGroup(ctx, freeModel, "fresh auto key", "Fresh", "1.0", 1_000_000_000_000, testNow)
	}); err != nil {
		t.Fatalf("AssignGroup on unlocked model: %v", err)
	}
	if after := countGroups(); after != before+1 {
		t.Fatalf("model_groups = %d, want %d (an unlocked row must still create its group)", after, before+1)
	}
	freeRow := readGroupRow(t, db, freeModel)
	if freeRow.groupID == "" || freeRow.groupID == string(manualGroupID) {
		t.Fatalf("free model group_id = %q, want a new group", freeRow.groupID)
	}

	// ③ 缺行：ErrNotFound（与既有行为一致）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "no-orphan-missing", "whatever", "Whatever", "1.0", 1_000_000_000_000, testNow)
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model err = %v, want ErrNotFound", err)
	}

	// ④ 判定顺序：`读 group_locked` 在 `versionSort < 0` 之前，所以"缺行 + 负排序键"
	// 报 ErrNotFound 而不是校验错误（与 SQLite 侧同一条断言，钉住两侧顺序一致）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, "no-orphan-missing", "k", "K", "1.0", -1, testNow)
	}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model with negative sort err = %v, want ErrNotFound（缺少行先于排序键校验）", err)
	}
	// 已有行 + 负排序键仍然是校验错误（锁定与否都一样：version_sort 参与收敛）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().AssignGroup(ctx, lockedModel, "k", "K", "1.0", -1, testNow)
	}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("locked model with negative sort err = %v, want domain.ErrValidation", err)
	}
	if after := readGroupRow(t, db, lockedModel); after != lockedRow {
		t.Fatalf("rejected negative sort changed the locked row: before %+v after %+v", lockedRow, after)
	}
}

// TestGroupListHidesEmptyGroups 钉住 List 的"空组不可见"口径：
//   - 0 成员的组不出现在 List 里（管理端列表不该被拆分后的空壳灌满）；
//   - 行**仍在库里**：Get 仍能取到它（本版没有删除组的命令，"它还在"由 Get 证明）；
//   - 有成员的组照常出现在列表里。
//
// 与 internal/persistence/sqlite/groups_test.go 的同名用例逐条等价：两侧口径必须一致，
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
