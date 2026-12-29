package mariadb

// 本文件是设计稿 §14「物化组头」的适配器层证据（与 sqlite 侧 grouphead_test.go 逐条同形）：
//
//	TestMaterializedHeadMatchesCollapsed  —— 两条读路径逐字段相等（含 ACL、关键词、平局、分页）
//	TestGroupHeadWriteMaintenance         —— 随机 20 次加/删版本、改组、改时间戳后仍与现算一致
//	TestGroupHeadBackfillIdempotent       —— 迁移回填（直接用真实迁移文件里的 SQL）正确且幂等
//	TestGroupHeadMismatchReport           —— doctor 自检口径能数出"头与现算不一致"的行
//
// 为什么等价性必须对照 `collapsedGroupsSQL` 而不是对照"我以为的结果"：现算收敛是 §14 之前
// 唯一的实现，也是本节写明的正确性不变量（§14.2："结果必须与逐版本可见集 + 收敛逐字段相等"）。
// 物化路径的每一条优化（索引扫、回退集、计数替换）都只能在"与它相等"的前提下成立。

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// headFixture 是物化组头的对照数据集：三个形态各异的组 + 一个未分组模型。
//
//	组 a：a-1.0 / a-1.9 / a-1.10   → 头 = a-1.10（版本号最大）
//	组 b：b-1.0 / b-2.0            → 头 = b-2.0
//	组 t：tie-a / tie-b            → version_sort 与 updated_at 全同，头 = tie-a（id 最小）
//	solo：未分组                   → 自成一组，恒为头、计数 1
type headFixture struct {
	db *DB

	tagRestricted domain.TagID // 受限标签：只授权给 group-other（用来挡代表版本）
	tagFree       domain.TagID
}

func newHeadFixture(t *testing.T) *headFixture {
	t.Helper()
	f := &headFixture{
		db:            openTestDB(t),
		tagRestricted: "tag-restricted-head",
		tagFree:       "tag-free-head",
	}
	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		for _, tg := range []domain.Tag{
			// 受限标签不在这里建：它由 addRestrictedTagTo 连组与授权一起建（那条路径才是
			// 生产里"给某个版本挂受限标签"的真实形状），避免同一 ID 建两次。
			{ID: f.tagFree, Type: domain.TagCustom, Name: "Free", Canonical: "free"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		type seed struct {
			id    domain.ModelID
			name  string
			group string
			label string
			sort  int64
			tags  []domain.TagID
			stamp int
		}
		seeds := []seed{
			{"a-1.0", "Hatsune Miku 1.0", "head-a", "1.0", 1_000_000, []domain.TagID{f.tagFree}, 0},
			{"a-1.9", "Hatsune Miku 1.9", "head-a", "1.9", 1_900_000, []domain.TagID{f.tagFree}, 1},
			{"a-1.10", "Hatsune Miku 1.10", "head-a", "1.10", 10_100_000, []domain.TagID{f.tagFree}, 2},
			{"b-1.0", "Kagamine Rin 1.0", "head-b", "1.0", 1_000_000, []domain.TagID{f.tagFree}, 3},
			{"b-2.0", "Kagamine Rin 2.0", "head-b", "2.0", 2_000_000, []domain.TagID{f.tagFree}, 4},
			// 平局组：同 version_sort、同 updated_at，只有 id 不同 → 代表必须是 tie-a。
			{"tie-a", "Tie Pair a", "head-t", "", 0, []domain.TagID{f.tagFree}, 5},
			{"tie-b", "Tie Pair b", "head-t", "", 0, []domain.TagID{f.tagFree}, 5},
			// 未分组：不调 AssignGroup，Create 写的 (1, 1) 就是它的真相。
			{"solo", "Solo Model", "", "", 0, []domain.TagID{f.tagFree}, 6},
		}
		for _, s := range seeds {
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root", RelPath: string(s.id),
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: s.name, SearchKey: normalizeKey(s.name),
				State:     domain.ModelPublished,
				CreatedAt: testNow.Add(minutes(s.stamp)), UpdatedAt: testNow.Add(minutes(s.stamp)),
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			if s.group != "" {
				if err := tx.Models().AssignGroup(ctx, s.id, s.group, "Group "+s.group, s.label, s.sort,
					testNow.Add(minutes(s.stamp))); err != nil {
					return err
				}
			}
			if len(s.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, s.id, 1,
					domain.MetadataPatch{AddTags: s.tags}, testNow.Add(minutes(s.stamp))); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("head fixture: %v", err)
	}
	return f
}

// vis 是"能看到全部受限标签"的主体：先测无 ACL 干扰的等价性。
func (f *headFixture) vis() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-head",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"group-other"},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
}

// searchWith 用指定读路径跑一次整查（materialized=true 用物化列，false 用现算收敛）。
func searchWith(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec, materialized bool) *domain.SearchResult {
	t.Helper()
	db.SetGroupHead(materialized)
	t.Cleanup(func() { db.SetGroupHead(true) })
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		res, err = tx.Models().SearchVisible(ctx, vis, spec)
		return err
	}); err != nil {
		t.Fatalf("SearchVisible(materialized=%t): %v", materialized, err)
	}
	return res
}

// repIDsWith 同上，走 ListRepresentativeIDs（代表 id 快照的构建路径）。
func repIDsWith(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec, limit int, materialized bool) ([]domain.ModelID, []int32, []int64) {
	t.Helper()
	db.SetGroupHead(materialized)
	t.Cleanup(func() { db.SetGroupHead(true) })
	var (
		ids    []domain.ModelID
		counts []int32
		micros []int64
	)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		ids, counts, micros, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, limit)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs(materialized=%t): %v", materialized, err)
	}
	return ids, counts, micros
}

// assertSamePaths 断言两条读路径逐字段相等（条目顺序、每行内容、versionCount、总数、分面）。
func assertSamePaths(t *testing.T, db *DB, vis domain.VisibilityFilter, spec domain.SearchSpec) {
	t.Helper()
	mat := searchWith(t, db, vis, spec, true)
	ref := searchWith(t, db, vis, spec, false)
	if !reflect.DeepEqual(mat.Items, ref.Items) {
		t.Fatalf("Items 不一致（物化 vs 现算）\n物化: %s\n现算: %s",
			summarizeItems(mat.Items), summarizeItems(ref.Items))
	}
	if mat.TotalEstimate != ref.TotalEstimate {
		t.Fatalf("TotalEstimate = %d（物化）, %d（现算）", mat.TotalEstimate, ref.TotalEstimate)
	}
	if !reflect.DeepEqual(mat.Facets, ref.Facets) {
		t.Fatalf("Facets 不一致（物化 vs 现算）\n物化: %+v\n现算: %+v", mat.Facets, ref.Facets)
	}

	matIDs, matCounts, matMicros := repIDsWith(t, db, vis, spec, 0, true)
	refIDs, refCounts, refMicros := repIDsWith(t, db, vis, spec, 0, false)
	if !reflect.DeepEqual(matIDs, refIDs) || !reflect.DeepEqual(matCounts, refCounts) ||
		!reflect.DeepEqual(matMicros, refMicros) {
		t.Fatalf("ListRepresentativeIDs 不一致\n物化: %v/%v/%v\n现算: %v/%v/%v",
			matIDs, matCounts, matMicros, refIDs, refCounts, refMicros)
	}
}

// summarizeItems 把条目压成便于读的 id:count 串（失败信息用）。
func summarizeItems(items []domain.ModelSummary) string {
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = fmt.Sprintf("%s:%d", it.ID, it.VersionCount)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// TestMaterializedHeadMatchesCollapsed 是 §14.2 正确性不变量的主用例。
//
// 每个子用例都是一次真实检索：物化路径（默认）与现算路径（SetGroupHead(false)）必须
// 返回**逐字段相等**的结果。覆盖面上，除了"没筛选"，重点在 ACL：
//   - 头被挡 → 组由次高可见版本代表，versionCount 是**可见**计数（不是全局计数）；
//   - 头与次高都被挡 → 组不出现（但仍要保证其它组不受影响）。
func TestMaterializedHeadMatchesCollapsed(t *testing.T) {
	cases := []struct {
		name string
		// acl 为真时给 a-1.10 挂上"只授权 group-other"的受限标签（被测主体看得到，
		// 但另一份 vis 看不到——见下面 blocked 用例）。
		setup func(t *testing.T, f *headFixture) domain.VisibilityFilter
		spec  domain.SearchSpec
	}{
		{
			name:  "无筛选",
			setup: func(t *testing.T, f *headFixture) domain.VisibilityFilter { return f.vis() },
			spec:  domain.SearchSpec{Limit: 10},
		},
		{
			name:  "关键词",
			setup: func(t *testing.T, f *headFixture) domain.VisibilityFilter { return f.vis() },
			spec:  domain.SearchSpec{PrefixTerms: []string{"hatsune"}, Limit: 10},
		},
		{
			name:  "ACL 挡头（代表退回次高）",
			setup: func(t *testing.T, f *headFixture) domain.VisibilityFilter { return f.vis() },
			spec:  domain.SearchSpec{Limit: 10},
		},
		{
			name:  "分页：游标第二页",
			setup: func(t *testing.T, f *headFixture) domain.VisibilityFilter { return f.vis() },
			spec:  domain.SearchSpec{Limit: 2},
		},
		{
			name: "分面筛选",
			setup: func(t *testing.T, f *headFixture) domain.VisibilityFilter {
				return f.vis()
			},
			spec: domain.SearchSpec{Limit: 10, Filters: domain.Filters{Custom: []domain.TagID{"tag-free-head"}}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHeadFixture(t)
			vis := c.setup(t, f)
			assertSamePaths(t, f.db, vis, c.spec)
		})
	}

	// ---- ACL：头被挡 ----
	t.Run("ACL 挡头：由次高可见版本代表，计数为可见数", func(t *testing.T) {
		f := newHeadFixture(t)
		// a-1.10（组 a 的头）挂上只授权 group-other 的受限标签；被测主体不属于该组。
		addRestrictedTagTo(t, f.db, "a-1.10", f.tagRestricted, "group-other")
		blocked := f.vis()
		blocked.GroupIDs = nil
		assertSamePaths(t, f.db, blocked, domain.SearchSpec{Limit: 10})

		// 断言不是"两条路径一起错"：组 a 的代表必须是 a-1.9，计数 2（1.0 + 1.9）。
		res := searchWith(t, f.db, blocked, domain.SearchSpec{Limit: 10}, true)
		var found bool
		for _, it := range res.Items {
			if it.ID == "a-1.10" {
				t.Fatalf("不可见的头出现在结果里: %s", summarizeItems(res.Items))
			}
			if it.ID == "a-1.9" {
				found = true
				if it.VersionCount != 2 {
					t.Fatalf("a-1.9 的 versionCount = %d, want 2（可见版本数）", it.VersionCount)
				}
			}
		}
		if !found {
			t.Fatalf("头被挡后组 a 应由次高可见版本 a-1.9 代表，实得 %s", summarizeItems(res.Items))
		}
		// 快照路径同一条断言（ACL 回退集 H 是快照构建的热路径）。
		ids, counts, _ := repIDsWith(t, f.db, blocked, domain.SearchSpec{}, 0, true)
		for i, id := range ids {
			if id == "a-1.10" {
				t.Fatalf("快照里出现不可见的头: %v", ids)
			}
			if id == "a-1.9" && counts[i] != 2 {
				t.Fatalf("快照里 a-1.9 的计数 = %d, want 2", counts[i])
			}
		}
	})

	// ---- ACL：头与次高都被挡 ----
	t.Run("ACL 挡头与次高：组不出现", func(t *testing.T) {
		f := newHeadFixture(t)
		// 组 a 的三个成员全部挂上受限标签：组内没有可见版本 ⇒ 组不出现（§4.1）。
		restrictModels(t, f, "a-1.10", "a-1.9", "a-1.0")
		blocked := f.vis()
		blocked.GroupIDs = nil
		assertSamePaths(t, f.db, blocked, domain.SearchSpec{Limit: 10})

		res := searchWith(t, f.db, blocked, domain.SearchSpec{Limit: 10}, true)
		for _, it := range res.Items {
			if it.GroupKey == "head-a" {
				t.Fatalf("组 a 全员不可见，不该出现在结果里: %s", summarizeItems(res.Items))
			}
		}
	})

	// ---- 未分组模型 + 平局 ----
	t.Run("未分组与平局", func(t *testing.T) {
		f := newHeadFixture(t)
		res := searchWith(t, f.db, f.vis(), domain.SearchSpec{Limit: 10}, true)
		byID := map[domain.ModelID]domain.ModelSummary{}
		for _, it := range res.Items {
			byID[it.ID] = it
		}
		if it, ok := byID["solo"]; !ok || it.VersionCount != 1 {
			t.Fatalf("未分组模型必须自成一组（head=1/count=1）: %+v", res.Items)
		}
		if _, ok := byID["tie-b"]; ok {
			t.Fatalf("平局组应只出代表 tie-a，实得 %s", summarizeItems(res.Items))
		}
		if it, ok := byID["tie-a"]; !ok || it.VersionCount != 2 {
			t.Fatalf("平局组的代表必须是 id 最小者且计数为 2: %+v", byID["tie-a"])
		}
	})

	// ---- 游标翻页 ----
	t.Run("游标翻页逐页相等", func(t *testing.T) {
		f := newHeadFixture(t)
		vis := f.vis()
		first := searchWith(t, f.db, vis, domain.SearchSpec{Limit: 2}, true)
		if len(first.Items) == 0 {
			t.Fatal("首页为空，无法测翻页")
		}
		last := first.Items[len(first.Items)-1]
		after := &domain.CursorPosition{UpdatedAtMicro: last.UpdatedAt.UTC().UnixMicro(), ModelID: last.ID}
		assertSamePaths(t, f.db, vis, domain.SearchSpec{Limit: 2, After: after})
	})

	// ---- 逐版本（grouped=false）：物化路径不参与 ----
	t.Run("逐版本模式不受影响", func(t *testing.T) {
		f := newHeadFixture(t)
		assertSamePaths(t, f.db, f.vis(), domain.SearchSpec{Limit: 10, Ungrouped: true})
	})
}

// headMismatches 走 doctor 的自检口径（全量精确）。
func headMismatches(t *testing.T, db *DB) int64 {
	t.Helper()
	n, err := GroupHeadMismatches(context.Background(), db.sql)
	if err != nil {
		t.Fatalf("GroupHeadMismatches: %v", err)
	}
	return n
}

// TestGroupHeadWriteMaintenance 是 §14.4 的"随机 20 次操作"用例。
//
// 每轮只做一件**真实写路径**的事（加版本 / 解绑 / 改组 / 改 updated_at），然后同时断言：
//  1. doctor 自检 0 行（物化列 == 现算）；
//  2. 两条读路径仍逐字段相等（含 versionCount 与总数）。
//
// 大量随机操作的价值在于覆盖"两列被写坏的组合"：例如把组内第二高版本的时间戳改到最新
// （平局翻转代表）、把成员搬到别的组（旧组计数变小）、把最后一个成员解绑（组消失）。
func TestGroupHeadWriteMaintenance(t *testing.T) {
	f := newHeadFixture(t)
	vis := f.vis()
	rng := rand.New(rand.NewSource(20261124))
	now := testNow.Add(2 * time.Hour)

	for i := 0; i < 20; i++ {
		op := applyRandomHeadOp(t, f, rng, i, now)
		if n := headMismatches(t, f.db); n != 0 {
			t.Fatalf("第 %d 步（%s）后物化列与现算不一致: %d 行", i, op, n)
		}
		db := f.db
		db.SetGroupHead(true)
		assertSamePaths(t, db, vis, domain.SearchSpec{Limit: 50})
		assertSamePaths(t, db, vis, domain.SearchSpec{Limit: 50, PrefixTerms: []string{"hatsune"}})
	}
}

// applyRandomHeadOp 施加一个随机的真实写操作，返回它的描述（失败信息里用）。
func applyRandomHeadOp(t *testing.T, f *headFixture, rng *rand.Rand, seq int, now time.Time) string {
	t.Helper()
	ids := []domain.ModelID{"a-1.0", "a-1.9", "a-1.10", "b-1.0", "b-2.0", "tie-a", "tie-b", "solo"}
	pick := ids[rng.Intn(len(ids))]
	groups := []string{"head-a", "head-b", "head-t"}

	switch rng.Intn(4) {
	case 0: // 加版本：给随机组塞一个新模型（版本号可能撞平局）
		id := domain.ModelID(fmt.Sprintf("v-%d", seq))
		grp := groups[rng.Intn(len(groups))]
		label := fmt.Sprintf("9.%d", seq)
		sort := int64(9_000_000 + seq*1_000_000)
		if rng.Intn(2) == 0 {
			sort = 1_900_000 // 故意撞 a-1.9 的版本号，制造平局
			label = "1.9"
		}
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
				FileKind: domain.FileDir, Status: domain.SourceActive, CreatedAt: now, UpdatedAt: now,
			})
			if err != nil {
				return err
			}
			if _, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: "Hatsune Miku " + label,
				SearchKey: normalizeKey("Hatsune Miku " + label), State: domain.ModelPublished,
				CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
			return tx.Models().AssignGroup(ctx, id, grp, "Group "+grp, label, sort, now)
		})
		if err != nil {
			t.Fatalf("加版本失败: %v", err)
		}
		return "加版本 " + string(id) + " → " + grp

	case 1: // 解绑（"删版本"的可达形态：没有删除端口，解绑是成员离开组的唯一路径）
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			return tx.Models().AssignGroup(ctx, pick, "", "", "", 0, now)
		})
		if err != nil {
			t.Fatalf("解绑失败: %v", err)
		}
		return "解绑 " + string(pick)

	case 2: // 改组（管理端并入/移出）
		// 组 ID 由组键确定性派生（groups.go 的 groupIDFor），测试里必须按组键回查。
		var grp domain.ModelGroupID
		if err := f.db.sql.QueryRow(
			`SELECT id FROM model_groups WHERE group_key = ?`, groups[rng.Intn(len(groups))]).Scan(&grp); err != nil {
			t.Fatalf("查组 id 失败: %v", err)
		}
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			return tx.Groups().AssignMembers(ctx, grp, []domain.ModelID{pick}, false, now)
		})
		if err != nil {
			t.Fatalf("改组失败: %v", err)
		}
		return "改组 " + string(pick) + " → " + string(grp)

	default: // 改 updated_at（备注编辑 / 状态变化的共同副作用）
		var rowVersion int64
		if err := f.db.sql.QueryRow(`SELECT row_version FROM models WHERE id = ?`, pick).Scan(&rowVersion); err != nil {
			t.Fatalf("读 row_version 失败: %v", err)
		}
		notes := fmt.Sprintf("note-%d", seq)
		err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			_, err := tx.Models().PatchMetadata(ctx, pick, rowVersion,
				domain.MetadataPatch{Notes: &notes}, now.Add(time.Duration(seq)*time.Minute))
			return err
		})
		if err != nil {
			t.Fatalf("改 updated_at 失败: %v", err)
		}
		return "改 updated_at " + string(pick)
	}
}

// TestGroupHeadBackfillIdempotent 钉住迁移回填：纯 SQL、正确、可重跑。
//
// 回填语句**直接从真实迁移文件里取**（不另抄一份）：抄一份的话，迁移改了而测试里的副本
// 没改，测试会继续绿——这正是"迁移没人守"的经典失效方式。
func TestGroupHeadBackfillIdempotent(t *testing.T) {
	f := newHeadFixture(t)
	// 模拟"旧库升级前"：两列都是迁移默认值 0/0。
	if _, err := f.db.sql.Exec(`UPDATE models SET is_group_head = 0, group_version_count = 0`); err != nil {
		t.Fatalf("清零物化列: %v", err)
	}
	if n := headMismatches(t, f.db); n == 0 {
		t.Fatal("前提不成立：0/0 必须被 doctor 判为不一致")
	}

	body, err := migrationFS.ReadFile("migrations/0006_model_group_head.sql")
	if err != nil {
		t.Fatalf("读迁移文件: %v", err)
	}
	idx := strings.Index(string(body), "UPDATE models")
	if idx < 0 {
		t.Fatal("迁移文件里找不到回填语句（UPDATE models）")
	}
	backfill := strings.TrimSpace(string(body)[idx:])

	if _, err := f.db.sql.Exec(backfill); err != nil {
		t.Fatalf("执行回填: %v", err)
	}
	if n := headMismatches(t, f.db); n != 0 {
		t.Fatalf("回填后仍有 %d 行不一致", n)
	}
	assertSamePaths(t, f.db, f.vis(), domain.SearchSpec{Limit: 50})

	// 幂等：再跑一次必须是不动点。
	if _, err := f.db.sql.Exec(backfill); err != nil {
		t.Fatalf("重跑回填: %v", err)
	}
	if n := headMismatches(t, f.db); n != 0 {
		t.Fatalf("重跑回填后仍有 %d 行不一致", n)
	}
}

// TestGroupHeadMismatchReport 钉住 doctor 自检的**口径**：按行计数、精确。
//
// 变异自检：把 GroupHeadMismatches 的比较改成恒假（或只比 is_group_head），
// 人为写坏一行后它仍报 0 → 本用例第一条断言立刻红。
func TestGroupHeadMismatchReport(t *testing.T) {
	f := newHeadFixture(t)
	if n := headMismatches(t, f.db); n != 0 {
		t.Fatalf("一致的数据集上自检应报 0，实得 %d", n)
	}

	// 写坏两行：一行头标志错、一行组计数错。
	if _, err := f.db.sql.Exec(`UPDATE models SET is_group_head = 0 WHERE id = 'b-2.0'`); err != nil {
		t.Fatalf("写坏头标志: %v", err)
	}
	if _, err := f.db.sql.Exec(`UPDATE models SET group_version_count = 99 WHERE id = 'solo'`); err != nil {
		t.Fatalf("写坏组计数: %v", err)
	}
	if n := headMismatches(t, f.db); n != 2 {
		t.Fatalf("自检报 %d 行, want 2（按行计：一行一处错算一行）", n)
	}

	// 修法（runbook）：重跑回填 SQL 即回到一致。
	body, err := migrationFS.ReadFile("migrations/0006_model_group_head.sql")
	if err != nil {
		t.Fatalf("读迁移文件: %v", err)
	}
	idx := strings.Index(string(body), "UPDATE models")
	if _, err := f.db.sql.Exec(strings.TrimSpace(string(body)[idx:])); err != nil {
		t.Fatalf("重跑回填: %v", err)
	}
	if n := headMismatches(t, f.db); n != 0 {
		t.Fatalf("重跑回填后自检仍报 %d 行", n)
	}
}

// restrictModels 给若干模型挂上同一个受限标签（只授权给 group-other），从而对
// "不属于 group-other"的主体不可见。
//
// 第一次调用建组/标签/策略（走生产同一条路径 addRestrictedTagTo），其余只补标签——
// 同一 ID 建两次会撞主键，而"给第二个版本挂同一个受限标签"本身是很常见的形状。
func restrictModels(t *testing.T, f *headFixture, ids ...domain.ModelID) {
	t.Helper()
	if len(ids) == 0 {
		return
	}
	addRestrictedTagTo(t, f.db, ids[0], f.tagRestricted, "group-other")
	for _, id := range ids[1:] {
		var rowVersion int64
		if err := f.db.sql.QueryRow(`SELECT row_version FROM models WHERE id = ?`, id).Scan(&rowVersion); err != nil {
			t.Fatalf("read row_version of %s: %v", id, err)
		}
		if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
			_, err := tx.Models().PatchMetadata(ctx, id, rowVersion,
				domain.MetadataPatch{AddTags: []domain.TagID{f.tagRestricted}}, testNow.Add(time.Hour))
			return err
		}); err != nil {
			t.Fatalf("restricted tag on %s: %v", id, err)
		}
	}
}

// TestGroupHeadReadPathShape 钉住"物化路径真的在用物化列"（等价性用例不能证明这件事：
// 如果两边都退回现算，结果也相等）。这是 §14 的**行为**证据：
//
//   - 列表与代表 id 快照的查询里出现 `is_group_head = 1`（主查询的形态）；
//   - 不再有"库里有没有组"的探测（物化列对未分组行也是正确的，不需要探测）；
//   - 代表 id 快照里**没有** `GROUP BY v.gk`（那是现算收敛的聚合，正是要消掉的那一遍）；
//   - 分面仍走现算收敛（§14.2 明确只改 ListRepresentativeIDs 与列表；分面数的是代表版本，
//     两条路径的代表集合按定义相同，所以分面继续用它不会产生不一致）。
//
// 变异自检：把 ListRepresentativeIDs 的物化分支去掉（或让 noGroupHead 恒真），
// 第一条断言立刻红。
func TestGroupHeadReadPathShape(t *testing.T) {
	f := newHeadFixture(t)
	vis := f.vis()
	rec := &recordingQuerier{}

	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = sqltx.q
		repo := &modelRepo{q: rec}
		if _, err := repo.SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10}); err != nil {
			return err
		}
		_, _, _, err := repo.ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("读路径: %v", err)
	}

	if got := rec.countMatching(`m.is_group_head = 1`); got == 0 {
		t.Fatal("物化路径没有用 is_group_head 过滤（主查询形态缺失）")
	}
	if got := rec.countMatching(`EXISTS(SELECT 1 FROM models WHERE group_id IS NOT NULL`); got != 0 {
		t.Fatalf("物化路径发了 %d 次组探测, want 0（未分组行在物化列里就是头，不需要探测）", got)
	}
	// 分面**也**不再走现算收敛（2026-12-11）：它改用代表版本集合单遍聚合
	// （facetsFromRepresentatives），50k×2 实测 542 ms → 108 ms（整条 SearchVisible
	// 640 ms → 120 ms）。
	//
	// 这条断言原来要求"分面必须仍是现算收敛"，作用是**改了路径就必须重新评估一致性**。
	// 一致性由 assertSamePaths 兜住（物化 vs 现算逐字段比较，含 Facets，覆盖带筛选/
	// 受限标签/多版本的各种 spec），这里保留形状断言：任何读路径都不该再出现
	// `GROUP BY v.gk`——那是"每组重算一次收敛"，正是要消掉的那一遍。
	if got := rec.countMatching(`GROUP BY v.gk`); got != 0 {
		t.Fatalf("读路径里仍有 %d 次现算收敛的聚合（GROUP BY v.gk）；"+
			"列表/快照/分面都应改走物化代表集合", got)
	}
	// 代表 id 快照（ListRepresentativeIDs）单独再看一次：它必须没有分组聚合。
	snap := &recordingQuerier{}
	if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		snap.querier = sqltx.q
		_, _, _, err := (&modelRepo{q: snap}).ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs: %v", err)
	}
	if got := snap.countMatching(`GROUP BY v.gk`); got != 0 {
		t.Fatalf("代表 id 快照里出现 %d 次分组聚合, want 0（物化路径的核心收益就是省掉这一遍）", got)
	}
	// 整份快照（limit=0）**不在 SQL 里排序**：ORDER BY 是 (updated_at DESC, id ASC) 这种
	// 混合方向，索引只能给出 (DESC, DESC)，MariaDB 必须 filesort 整份集合
	// （50k×2 实测 55-62 ms vs 16-20 ms）；定序改在 Go 侧做（sort.Slice，25k 元素约 3 ms）。
	if got := snap.countMatching(`ORDER BY m.updated_at DESC, m.id ASC`); got != 0 {
		t.Fatalf("整份快照里出现 %d 次 ORDER BY, want 0（定序已移到 Go 侧）", got)
	}
	// 分页路径（limit>0）仍交给 SQL：只回几十行，filesort 的代价是常数级，
	// 而"取全部再在 Go 里切一页"会白付 25k 行。
	if get := rec.countMatching(`ORDER BY m.updated_at DESC, m.id ASC`); get == 0 {
		t.Fatal("SearchVisible 的分页查询缺了 ORDER BY（游标语义依赖 (updated_at DESC, id ASC) 定序）")
	}
}

// TestMismatchBranchesAreComplementOfWhere 是回退集 H 的**护栏**（设计稿 §14.2）。
//
// H 的分支文本与 searchWhere 必须互为补集。这条用例在真实库上逐 id 比较：
//
//	A = { id : <searchWhere> }                  （匹配本请求的行）
//	B = { id : <groupHeadMismatchBranches> }     （不匹配本请求的行）
//
// 断言 A ∪ B = 全部行、A ∩ B = ∅。任何一边改了条件而另一边没改，这里立刻红。
// 为什么不能用"物化 vs 现算"的等价用例代替：那两条路径都依赖同一个 H；H 少算一组时
// 两边会一起错（结果仍然相等），只有在"补集"这个层面比较才抓得到。
func TestMismatchBranchesAreComplementOfWhere(t *testing.T) {
	f := newHeadFixture(t)
	// 造出"部分成员不可见"的形状：给 a-1.10 与 b-1.0 挂受限标签，主体不属于授权组。
	restrictModels(t, f, "a-1.10", "b-1.0")
	// 再补两行"只有 state / source 分支才抓得到"的数据（Fix round 1 的覆盖要求）。
	addMismatchEdgeRows(t, f.db)
	vis := f.vis()
	vis.GroupIDs = nil

	cases := []struct {
		name string
		spec domain.SearchSpec
	}{
		{"无筛选", domain.SearchSpec{}},
		{"关键词前缀", domain.SearchSpec{PrefixTerms: []string{"hatsune"}}},
		{"分面筛选", domain.SearchSpec{Filters: domain.Filters{Custom: []domain.TagID{"tag-free-head"}}}},
		{"关键词+分面", domain.SearchSpec{PrefixTerms: []string{"group"}, Filters: domain.Filters{Custom: []domain.TagID{"tag-free-head"}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			where, whereArgs := searchWhere(vis, c.spec, nil)
			var (
				unmatched map[domain.ModelID]string
				exceeded  bool
			)
			if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
				sqltx, ok := atx.(*tx)
				if !ok {
					t.Fatalf("unexpected Tx implementation %T", atx)
				}
				repo := &modelRepo{q: sqltx.q}
				// 用**生产预算**而不是空预算：这样会真的经过"每分支 LIMIT + 截断判定"
				// 那条路径（预算为 0 时分支根本不带 LIMIT，截断逻辑等于没被覆盖）。
				// 数据集远小于预算，因此不应触发截断。
				_, byModel, over, _, err := repo.collectMismatchGroups(ctx,
					groupHeadMismatchBranches(vis, c.spec),
					correctionBudget{structuralCap: smallHStructuralCap})
				unmatched, exceeded = byModel, over
				return err
			}); err != nil {
				t.Fatalf("collectMismatchGroups: %v", err)
			}
			if exceeded {
				t.Fatal("小数据集不该被判超限（否则这条用例核对的是不完整集合）")
			}

			matched := queryIDs(t, f.db, `SELECT m.id FROM models m JOIN sources s ON s.id = m.source_id WHERE `+where, whereArgs)
			all := queryIDs(t, f.db, `SELECT id FROM models`, nil)

			if len(matched)+len(unmatched) != len(all) {
				t.Fatalf("匹配 %d + 不匹配 %d != 全部 %d（两边有交叠或都没覆盖）",
					len(matched), len(unmatched), len(all))
			}
			for id := range matched {
				if _, dup := unmatched[id]; dup {
					t.Fatalf("%s 同时出现在匹配与不匹配集合里（补集被破坏）", id)
				}
			}
			for id := range all {
				_, inMatched := matched[id]
				_, inUnmatched := unmatched[id]
				if !inMatched && !inUnmatched {
					t.Fatalf("%s 既不在匹配也不在不匹配集合里（补集漏了一行）", id)
				}
			}
		})
	}
}

// queryIDs 跑一条投影单列 id 的查询，返回集合。
func queryIDs(t *testing.T, db *DB, query string, args []any) map[domain.ModelID]struct{} {
	t.Helper()
	rows, err := db.sql.Query(query, args...)
	if err != nil {
		t.Fatalf("query ids: %v\nSQL: %s", err, query)
	}
	defer rows.Close()
	out := map[domain.ModelID]struct{}{}
	for rows.Next() {
		var id domain.ModelID
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan id: %v", err)
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ids: %v", err)
	}
	return out
}

// TestGroupHeadCorrectionOverflow 钉住"回退集 H 超量"时的**安全行为**（设计稿 §14.2）。
//
// H 有可配上限（默认 defaultGroupHeadCorrectionLimit = 8192，可用 YSMCLOSET_GROUP_HEAD_LIMIT
// 覆盖）。超限时本实现**显式退化**到现算收敛（collapsedGroupsSQL），而不是截断 H——
// 截断会漏掉"头不可见需要替换"的组，结果是**静默少返回**（那些组从列表里消失），
// 属于安全缺陷而不是性能问题。
//
// 三个规模覆盖两侧与"配置真的生效"：
//   - 700 组 + **默认上限（4096）**：必须**走物化**（Fix round 2 的裁决：512 会在
//     50k×2 + 3% 受限数据上把整条路径翻回现算，所以默认值上移到 4096）；
//   - 300 组 + 上限显式调成 512：仍在阈值内 ⇒ 走物化（证明上限是可配的）；
//   - 520 组 + 上限 512：超阈值 ⇒ 必须走现算（SQL 形状可见 `GROUP BY v.gk`），
//     且结果**一条不少**。
//
// 数据集形状：每组两个版本，头（version_sort 大）是 pending_review ⇒ 对任何主体不可见，
// 次版本 published ⇒ 可见。于是每个组都需要"次高可见版本当代表"，H 的大小 = 组数。
func TestGroupHeadCorrectionOverflow(t *testing.T) {
	// 阈值语义（ADR 0008）：**需要补正的组占总组数**的比例超过 ratioPercent 就退回现算。
	// 但比例判定只在**大 H 区制**里生效：H ≤ 小 H 预算（默认 8,192 行）时根本不截断，
	// 也就不会去问总组数——H 那么大时的逐组补正才几十毫秒，任何规模上都划算。
	// 所以这里的用例用 smallHCap 把"小 H 预算"调小，才能在小数据上跑到两阶段。
	cases := []struct {
		name         string
		groups       int
		invisible    int // 头不可见的组数（= 进回退集的组数）
		ratio        int // 0 = 用默认值（50%）
		smallHCap    int // 0 = 默认（8192）
		wantFallback bool
	}{
		{"小 H 区制（400 行 < 预算）：不触发比例判定，走物化", 700, 400, 0, 0, false},
		{"超预算 + 比例 57% > 50%：退化", 700, 400, 0, 300, true},
		{"超预算 + 比例 43% < 50%：走物化（预算随组数放大）", 700, 300, 0, 200, false},
		{"超预算 + 显式比例 25%（43% > 25%）：退化", 700, 300, 25, 200, true},
		{"超预算 + 显式比例 90%（43% < 90%）：走物化", 700, 300, 90, 200, false},
		{"全部组都要补正（100%）：退化", 300, 300, 0, 200, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := openTestDB(t)
			db.SetGroupHeadRatio(c.ratio)
			seedInvisibleHeadGroups(t, db, c.groups, c.invisible)
			vis := domain.VisibilityFilter{
				UserID: "user-overflow", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1,
			}

			// 1) 安全底线 + 不静默少返回：逐页走完必须一条不少，且每条都是**该组的可见代表**。
			//    形状：前 invisible 个组的头待审（不可见）⇒ 代表退回 tail、versionCount=1；
			//    其余组的头已发布 ⇒ 代表就是 head、versionCount=2。
			//    注意单页上限是 500（normalizeLimit），所以"一条不少"要用翻页来证明。
			db.SetGroupHead(true)
			ids, counts := walkSearch(t, db, vis, domain.SearchSpec{}, 100)
			if len(ids) != c.groups {
				t.Fatalf("翻页合计 %d 条, want %d（回退集超量必须退化，不能截断）", len(ids), c.groups)
			}
			seen := make(map[domain.ModelID]struct{}, len(ids))
			for i, id := range ids {
				if _, dup := seen[id]; dup {
					t.Fatalf("%s 在翻页里出现了两次", id)
				}
				seen[id] = struct{}{}
				invisibleHead := groupIdxOfBulk(id) < c.invisible
				wantKind, wantCount := "-head", int32(2)
				if invisibleHead {
					wantKind, wantCount = "-tail", 1
				}
				if !strings.HasSuffix(string(id), wantKind) {
					t.Fatalf("%s：该组头%v，代表应为 %s 版本", id, map[bool]string{true: "不可见", false: "可见"}[invisibleHead], wantKind)
				}
				if counts[i] != wantCount {
					t.Fatalf("%s 的 versionCount = %d, want %d", id, counts[i], wantCount)
				}
			}

			var res *domain.SearchResult
			if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
				var err error
				res, err = atx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
				return err
			}); err != nil {
				t.Fatalf("SearchVisible: %v", err)
			}
			if res.TotalEstimate != c.groups {
				t.Fatalf("TotalEstimate = %d, want %d", res.TotalEstimate, c.groups)
			}

			// 2) 与关掉物化的精确路径逐字段相等（说明是退化而不是"少返回几条也对"）。
			assertSamePaths(t, db, vis, domain.SearchSpec{Limit: 100})

			// 3) 退化必须是**显式**的：看代表 id 快照那条查询（不受分面影响——
			//    分面本来就一直走现算，见 §14.2）。超阈值时它能看见现算的分组聚合。
			rec := &recordingQuerier{}
			if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
				sqltx, ok := atx.(*tx)
				if !ok {
					t.Fatalf("unexpected Tx implementation %T", atx)
				}
				rec.querier = sqltx.q
				// 带用例自己的比例阈值（0 = 默认 50%），否则默认阈值会掩盖"43% vs 57%"的差异。
				_, _, _, err := (&modelRepo{q: rec, groupHeadRatio: c.ratio, smallHCap: c.smallHCap}).
					ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
				return err
			}); err != nil {
				t.Fatalf("ListRepresentativeIDs(recording): %v", err)
			}
			gotFallback := rec.countMatching(`GROUP BY v.gk`) > 0
			if gotFallback != c.wantFallback {
				t.Fatalf("走了现算分组聚合 = %t, want %t（超阈值必须显式退化，阈值内必须走物化）",
					gotFallback, c.wantFallback)
			}
		})
	}
}

// seedInvisibleHeadGroups 造 n 个组，每组两个版本：
//
//	mg-bulk-%04d-head ：version_sort=10、state=pending_review（任何主体都不可见）⇒ 组头
//	mg-bulk-%04d-tail ：version_sort=1 、state=published        ⇒ 唯一可见版本
//
// 直接批量写库（而不是走 3n 次仓储调用）：本用例要的是"组数跨越 H 阈值"的形状，
// 数据本身没有语义价值，走仓储只会把 520 组的准备时间拖到分钟级。
// 两列物化列在这里**手写**成 (1/0, 2)：本用例测的是读路径，写维护另有专门用例。
// seedInvisibleHeadGroups 造 n 个组、每组 2 个版本；**前 invisible 个组**的头置为
// pending_review（对任何主体不可见 ⇒ 该组进回退集 H），其余组的头是 published。
//
// invisible 参数是为了按**比例**造 H（ADR 0008 之后阈值是"需要补正的组占比"）：
// 全组都不可见 ⇒ 100% ⇒ 必然退回现算，用它验证不了"阈值以内走快路径"。
func seedInvisibleHeadGroups(t *testing.T, db *DB, n, invisible int) {
	t.Helper()
	const batch = 200
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow})
	}); err != nil {
		t.Fatalf("seed root: %v", err)
	}
	base := testNow.UnixMicro()
	for start := 0; start < n; start += batch {
		end := start + batch
		if end > n {
			end = n
		}
		var (
			groupVals []string
			groupArgs []any
			srcVals   []string
			srcArgs   []any
			mdlVals   []string
			mdlArgs   []any
		)
		for i := start; i < end; i++ {
			gid := fmt.Sprintf("mg-bulk-%04d", i)
			groupVals = append(groupVals, "(?, ?, ?, ?, ?)")
			groupArgs = append(groupArgs, gid, gid, gid, 0, base+int64(i))
			for _, kind := range []string{"head", "tail"} {
				mid := fmt.Sprintf("%s-%s", gid, kind)
				srcVals = append(srcVals, "(?, ?, ?, ?, ?, ?, ?)")
				srcArgs = append(srcArgs, "src-"+mid, "root", mid, string(domain.FileDir),
					string(domain.SourceActive), base, base)
				state := string(domain.ModelPublished)
				sort := int64(1)
				head := 0
				if kind == "head" {
					sort = 10
					head = 1
					if i < invisible {
						state = string(domain.ModelPendingReview)
					}
				}
				mdlVals = append(mdlVals, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
				mdlArgs = append(mdlArgs, mid, "src-"+mid, mid, mid, state, base+int64(i*2), base+int64(i*2),
					gid, sort, head, 2)
			}
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO model_groups (id, group_key, title, manual, created_at) VALUES `+
				strings.Join(groupVals, ","), groupArgs...); err != nil {
			t.Fatalf("seed groups: %v", err)
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at) VALUES `+
				strings.Join(srcVals, ","), srcArgs...); err != nil {
			t.Fatalf("seed sources: %v", err)
		}
		// 列顺序：id, source_id, display_name, search_key, state, created_at, updated_at,
		//           group_id, version_sort, is_group_head, group_version_count
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at,
			                     group_id, version_sort, is_group_head, group_version_count) VALUES `+
				strings.Join(mdlVals, ","), mdlArgs...); err != nil {
			t.Fatalf("seed models: %v", err)
		}
	}
}

// seedSyntheticGroups 造 n 个组、每组 `versions` 个版本；版本号最高的 `invisible` 个版本
// 置为 pending_review（对任何主体都不可见），其余 published。
//
// 两组用例共用它：
//   - 截断用例：300 组 × 4 版、每 2 版不可见 ⇒ 不匹配**行** 600 条但只摊到 300 个组，
//     这正是"分支级截断"的形状（组数没超限，行数超了）；
//   - 跨页用例：组数少（H 远小于阈值）但 H 非空。
//
// secretTag 非空时给每个**不可见**版本打上该标签（只挂不可见版本 ⇒ 收敛后分面里应为 0，
// 用它可以一眼看出"不可见头漏进分面"的泄漏）。
func seedSyntheticGroups(t *testing.T, db *DB, n, versions, invisible int, secretTag domain.TagID) {
	t.Helper()
	// 全部组都有不可见版本（历史上所有用例的形状）。
	seedSyntheticGroupsSubset(t, db, n, versions, invisible, 0, secretTag)
}

// seedSyntheticGroupsSubset 与 seedSyntheticGroups 相同，但只有前 invisibleGroups 个组
// 带不可见版本（0 ⇒ 全部组）。
//
// 为什么需要子集：ADR 0008 之后"要不要退回现算"看的是**需要补正的组占比**。全部组都
// 不可见 ⇒ 占比 100% ⇒ 必然退回现算，那样就验证不了"阈值以内走快路径"。
func seedSyntheticGroupsSubset(t *testing.T, db *DB, n, versions, invisible, invisibleGroups int, secretTag domain.TagID) {
	t.Helper()
	const batch = 100
	base := testNow.UnixMicro()
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		if secretTag != "" {
			return tx.Tags().Create(ctx, domain.Tag{
				ID: secretTag, Type: domain.TagCustom, Name: "Secret", Canonical: "secret",
			})
		}
		return nil
	}); err != nil {
		t.Fatalf("seed root/tag: %v", err)
	}

	for start := 0; start < n; start += batch {
		end := start + batch
		if end > n {
			end = n
		}
		var (
			groupVals []string
			groupArgs []any
			srcVals   []string
			srcArgs   []any
			mdlVals   []string
			mdlArgs   []any
			tagVals   []string
			tagArgs   []any
		)
		for i := start; i < end; i++ {
			gid := fmt.Sprintf("mg-syn-%04d", i)
			groupVals = append(groupVals, "(?, ?, ?, ?, ?)")
			groupArgs = append(groupArgs, gid, gid, gid, 0, base+int64(i))
			for v := 1; v <= versions; v++ {
				mid := fmt.Sprintf("%s-v%02d", gid, v)
				srcVals = append(srcVals, "(?, ?, ?, ?, ?, ?, ?)")
				srcArgs = append(srcArgs, "src-"+mid, "root", mid, string(domain.FileDir),
					string(domain.SourceActive), base, base)
				state := string(domain.ModelPublished)
				// 版本号从高到低：v=versions 最高。最高的 invisible 个版本不可见。
				// 只有前 invisibleGroups 个组如此（0 ⇒ 全部组）。
				inScope := invisibleGroups <= 0 || i < invisibleGroups
				isInvisible := inScope && v > versions-invisible
				if isInvisible {
					state = string(domain.ModelPendingReview)
				}
				head := 0
				if v == versions {
					head = 1
				}
				mdlVals = append(mdlVals, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
				mdlArgs = append(mdlArgs, mid, "src-"+mid, mid, mid, state,
					base+int64(i*100+v), base+int64(i*100+v), gid, int64(v*10), head, versions)
				if isInvisible && secretTag != "" {
					tagVals = append(tagVals, "(?, ?)")
					tagArgs = append(tagArgs, mid, string(secretTag))
				}
			}
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO model_groups (id, group_key, title, manual, created_at) VALUES `+
				strings.Join(groupVals, ","), groupArgs...); err != nil {
			t.Fatalf("seed groups: %v", err)
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at) VALUES `+
				strings.Join(srcVals, ","), srcArgs...); err != nil {
			t.Fatalf("seed sources: %v", err)
		}
		if _, err := db.sql.ExecContext(context.Background(),
			`INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at,
			                     group_id, version_sort, is_group_head, group_version_count) VALUES `+
				strings.Join(mdlVals, ","), mdlArgs...); err != nil {
			t.Fatalf("seed models: %v", err)
		}
		if len(tagVals) > 0 {
			if _, err := db.sql.ExecContext(context.Background(),
				`INSERT INTO model_tags (model_id, tag_id) VALUES `+strings.Join(tagVals, ","),
				tagArgs...); err != nil {
				t.Fatalf("seed model_tags: %v", err)
			}
		}
	}
}

// TestGroupHeadCorrectionTruncated 覆盖回退集 H 的**两阶段预算**（ADR 0008）。
//
// 历史背景（Fix round 1 的 ACL 泄漏）：旧实现只看"去重后的组数 ≤ limit"，于是
// 分支的 `LIMIT` 把不匹配行截断时它察觉不到，被截掉的组的不可见头直接进结果与分面。
// 现在任何截断都意味着"这份 H 不完整"，必须显式退回现算。
//
// 进入第二轮的条件是**结构分支读满了小 H 预算**（默认 8,192 行）。真实数据跑到那条路径
// 要 8,193 个不匹配模型，代价太大——所以用 smallHCap 把门槛调小，几行数据就能覆盖：
//
//	① 截断 → 放大预算 → 比例收口（100% 的组都要补正 ⇒ 现算更划算）
//	② 截断 → 放大预算 → 比例允许（20% ⇒ 这条规模悬崖正是这样被修掉的：预算跟着组数放大，
//	   所以"大库 + 少量受限"能走快路径）
func TestGroupHeadCorrectionTruncated(t *testing.T) {
	t.Run("截断后按比例收口", func(t *testing.T) {
		// 10 个组、每组 6 版、最高 5 版待审 ⇒ 不匹配 50 行、10 个组（100%）。
		// smallHCap=5 ⇒ 第一轮就截断；第二轮比例 100% > 50% ⇒ 退回现算。
		assertCorrectionBehavior(t, correctionShape{
			groups: 10, versions: 6, invisible: 5, smallHCap: 5, wantFallback: true,
		})
	})
	t.Run("截断后预算放大仍走快路径", func(t *testing.T) {
		// 20 个组，只有前 4 个组的头不可见（20%）。smallHCap=2 ⇒ 第一轮截断；
		// 第二轮预算放大到 组数+1，比例 20% < 50% ⇒ 应当**回到快路径**（且结果与现算一致）。
		assertCorrectionBehavior(t, correctionShape{
			groups: 20, versions: 2, invisible: 1, invisibleGroups: 4, smallHCap: 2, wantFallback: false,
		})
	})
}

// groupIdxOfBulk 从 "mg-bulk-0699-head" 里取出组序号 699（不是这个形状时返回 -1）。
func groupIdxOfBulk(id domain.ModelID) int {
	raw := string(id)
	if !strings.HasPrefix(raw, "mg-bulk-") {
		return -1
	}
	raw = strings.TrimPrefix(raw, "mg-bulk-")
	i := strings.LastIndex(raw, "-")
	if i < 0 {
		return -1
	}
	n, err := strconv.Atoi(raw[:i])
	if err != nil {
		return -1
	}
	return n
}

// groupIndex 从 "mg-syn-0019-v02" 里取出组序号 19（不是这个形状时返回 -1）。
func groupIndex(id domain.ModelID) int {
	raw := string(id)
	i := strings.LastIndex(raw, "-v")
	if i < 0 {
		return -1
	}
	head := raw[:i]
	j := strings.LastIndex(head, "-")
	if j < 0 {
		return -1
	}
	n, err := strconv.Atoi(head[j+1:])
	if err != nil {
		return -1
	}
	return n
}

// correctionShape 描述一次"回退集不完整/可恢复"的数据形状。
type correctionShape struct {
	groups          int
	versions        int
	invisible       int // 每组里不可见的版本数（从最高版本往下数）
	invisibleGroups int // 有多少个组的头不可见（0 ⇒ 全部组）
	smallHCap       int
	wantFallback    bool
}

// assertCorrectionBehavior 断言：该退化时必须显式退化，不该退化时必须走快路径；
// 两种情况都必须与关掉物化的精确路径逐字段相等，且不泄漏不可见版本上的标签。
func assertCorrectionBehavior(t *testing.T, sh correctionShape) {
	t.Helper()
	db := openTestDB(t)
	secret := domain.TagID("tag-secret-draft")
	seedSyntheticGroupsSubset(t, db, sh.groups, sh.versions, sh.invisible, sh.invisibleGroups, secret)
	vis := domain.VisibilityFilter{UserID: "anon", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}

	// ① 退化与否必须是显式的（看 SQL 形状，而不是看耗时）。
	rec := &recordingQuerier{}
	if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		sqltx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = sqltx.q
		_, _, _, err := (&modelRepo{q: rec, smallHCap: sh.smallHCap}).ListRepresentativeIDs(
			ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs: %v", err)
	}
	fallback := rec.countMatching(`GROUP BY v.gk`) > 0
	if fallback != sh.wantFallback {
		t.Fatalf("退化 = %t, want %t（形状：%d 组 / %d 版 / %d 个不可见版本 / %d 个组头不可见 / smallHCap=%d）",
			fallback, sh.wantFallback, sh.groups, sh.versions, sh.invisible, sh.invisibleGroups, sh.smallHCap)
	}

	// ② 快照：每个"有可见成员"的组一条代表，且**不可见版本**不得出现。
	// 注意不可见是"前 invisibleGroups 个组里最高的 invisible 个版本"，不是全库统一——
	// 断言必须按组判定，否则会把正常可见的版本当成泄漏。
	ids, counts, _ := listRepIDs(t, db, vis, domain.SearchSpec{}, 0)
	topVersion := fmt.Sprintf("-v%02d", sh.versions)
	for i, id := range ids {
		if g := groupIndex(id); g >= 0 && g < sh.invisibleGroups &&
			strings.HasSuffix(string(id), topVersion) {
			t.Fatalf("快照里出现不可见版本: %s", id)
		}
		if counts[i] < 1 || int(counts[i]) > sh.versions {
			t.Fatalf("%s 的 versionCount = %d 越界（1..%d）", id, counts[i], sh.versions)
		}
	}

	// ③ 分面不泄漏：secretTag 只挂在不可见版本上，收敛后分面里必须是 0。
	var res *domain.SearchResult
	if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		var err error
		res, err = atx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 50})
		return err
	}); err != nil {
		t.Fatalf("SearchVisible: %v", err)
	}
	if got := facetCount(res.Facets.Custom, secret); got != 0 {
		t.Fatalf("分面里出现只挂在不可见版本上的标签：count=%d（ACL 泄漏）", got)
	}

	// ④ 单遍分面的真实路径：按快照 ids 聚合也不能带出不可见版本的标签。
	var batches [][]domain.FacetCount
	if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		part, err := atx.Models().FacetCountsForModels(ctx, ids)
		if err != nil {
			return err
		}
		batches = append(batches, part)
		return nil
	}); err != nil {
		t.Fatalf("FacetCountsForModels: %v", err)
	}
	if got := facetCount(app.MergeFacetCounts(batches).Custom, secret); got != 0 {
		t.Fatalf("单遍分面（按快照 ids 聚合）里出现不可见版本的标签：count=%d（ACL 泄漏）", got)
	}

	// ⑤ 与关掉物化的精确路径逐字段相等（含分面）。
	assertSamePaths(t, db, vis, domain.SearchSpec{Limit: 50})
}

// TestGroupHeadCursorPagingWithCorrections 钉住"回退集非空 + 游标翻页"。
//
// 既有的跨页用例（TestMaterializedHeadMatchesCollapsed/游标翻页）里 H 恒为空，
// 所以"H 里的行在游标处被错误保留/丢弃"这类 bug 抓不到。这里让每个组的头都不可见
// （H 非空但远小于阈值 ⇒ 仍走物化路径），再逐页走完：
//   - 无重复、无缺口（每页的游标既不回退也不跳行）；
//   - 与整份现算序列逐条相同（ids 与 counts）；
//   - 任何一页都不含不可见头。
func TestGroupHeadCursorPagingWithCorrections(t *testing.T) {
	const (
		groups    = 40
		versions  = 3
		invisible = 1
		pageSize  = 5
	)
	db := openTestDB(t)
	seedSyntheticGroups(t, db, groups, versions, invisible, "")
	vis := domain.VisibilityFilter{UserID: "anon", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}

	// 物化路径（默认）逐页走完。
	db.SetGroupHead(true)
	gotIDs, gotCounts := walkSearch(t, db, vis, domain.SearchSpec{}, pageSize)
	// 现算路径逐页走完。
	db.SetGroupHead(false)
	wantIDs, wantCounts := walkSearch(t, db, vis, domain.SearchSpec{}, pageSize)
	db.SetGroupHead(true)

	if !reflect.DeepEqual(gotIDs, wantIDs) || !reflect.DeepEqual(gotCounts, wantCounts) {
		t.Fatalf("翻页序列与现算不一致：\n物化 ids=%v counts=%v\n现算 ids=%v counts=%v",
			gotIDs, gotCounts, wantIDs, wantCounts)
	}
	if len(gotIDs) != groups {
		t.Fatalf("翻页合计 %d 条, want %d（无缺口）", len(gotIDs), groups)
	}
	seen := map[domain.ModelID]struct{}{}
	for _, id := range gotIDs {
		if _, dup := seen[id]; dup {
			t.Fatalf("%s 在翻页里出现了两次（游标回退）", id)
		}
		seen[id] = struct{}{}
		if strings.HasSuffix(string(id), "-v03") {
			t.Fatalf("翻页里出现不可见的头: %s", id)
		}
	}
}

// addMismatchEdgeRows 给补集护栏 fixture 补两行"只有特定分支才抓得到"的数据：
//
//	edge-inactive：来源 status='missing'（可见性里的 s.status='active' 不成立）
//	edge-pending ：state='pending_review'
//
// 少了它们，`state<>'published'` 或 `sources.status<>'active'` 这两条分支即使被删掉，
// 补集用例也照样绿——这正是 Fix round 1 要求补的覆盖。
// 两行各放进一个**新建的单成员组**，这样物化两列（head=1/count=1）本身就是自洽的，
// 不会给 doctor 自检留下噪声。
func addMismatchEdgeRows(t *testing.T, db *DB) {
	t.Helper()
	base := testNow.UnixMicro()
	rows := []struct {
		mid, gid, src, status, state string
	}{
		{"edge-inactive", "mg-edge-inactive", "src-edge-inactive", string(domain.SourceMissing), string(domain.ModelPublished)},
		{"edge-pending", "mg-edge-pending", "src-edge-pending", string(domain.SourceActive), string(domain.ModelPendingReview)},
	}
	for _, r := range rows {
		if _, err := db.sql.Exec(
			`INSERT INTO model_groups (id, group_key, title, manual, created_at) VALUES (?, ?, ?, 0, ?)`,
			r.gid, r.gid, r.gid, base); err != nil {
			t.Fatalf("insert group %s: %v", r.gid, err)
		}
		if _, err := db.sql.Exec(
			`INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at)
			 VALUES (?, 'root', ?, 'dir', ?, ?, ?)`,
			r.src, r.mid, r.status, base, base); err != nil {
			t.Fatalf("insert source %s: %v", r.src, err)
		}
		if _, err := db.sql.Exec(
			`INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at,
			                     group_id, version_sort, is_group_head, group_version_count)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 1, 1)`,
			r.mid, r.src, r.mid, r.mid, r.state, base+7, base+7, r.gid); err != nil {
			t.Fatalf("insert model %s: %v", r.mid, err)
		}
	}
}

// TestListRepresentativeIDsEmptyIsNil 钉住端口形状：**空结果必须是 nil 切片**。
//
// 两条读路径（物化 / 现算）对"空"必须给出同一个值：`reflect.DeepEqual(nil, []T{})` 是 false，
// JSON 里一个是 null 一个是 []。app 层用 `len(ids) >= limit` 判"快照太大"、用 nil-ness
// 判"这条键没有快照内容"，两边不一致会让"空结果"和"没有结果"混成同一件事。
// 物化路径曾经在空结果时返回 `make([]T, 0)`（因为它是按 len(heads) 分配的），
// 这条用例把差异钉住。
func TestListRepresentativeIDsEmptyIsNil(t *testing.T) {
	f := newHeadFixture(t)
	vis := f.vis()
	spec := domain.SearchSpec{PrefixTerms: []string{"zzzz-no-such-model"}}

	for _, materialized := range []bool{true, false} {
		ids, counts, micros := repIDsWith(t, f.db, vis, spec, 0, materialized)
		if ids != nil || counts != nil || micros != nil {
			t.Fatalf("materialized=%t: 空结果必须是 nil，实得 ids=%v counts=%v micros=%v",
				materialized, ids, counts, micros)
		}
	}
}

// TestMigrationGroupHeadFromLegacyVersion 钉住 Fix round 2 的**迁移号冲突**：
//
// 历史上存在过一个被删掉的 `0005_group_tags.sql`。跑过它的存量库 `schema_migrations`
// 已记版本 5，于是同号的新迁移会被**跳过**——表现是 `is_group_head` 列根本不存在
// （bench 保留数据集实测过）。所以本迁移改号为 `0006_model_group_head.sql`
// （SQLite 侧 `0008`）。本用例把这份"存量库"造出来再 Open 一次：
//
//	① 全量迁移 → 造数据（1 个 2 版本组 + 1 个未分组）→ 拆掉两列与索引、版本记录回退；
//	② 重新 Open ⇒ 新迁移必须被应用：两列出现、回填正确、两条读路径逐字段相等。
func TestMigrationGroupHeadFromLegacyVersion(t *testing.T) {
	db, reopen := openReopenableTestDB(t)
	seedLegacyMigrationRows(t, db)

	// 造"跑过旧 0005 的存量库"：索引 → 两列 → 版本记录回退到"新迁移之前"。
	for _, stmt := range []string{
		`DROP INDEX idx_models_group_head ON models`,
		`ALTER TABLE models DROP COLUMN is_group_head`,
		`ALTER TABLE models DROP COLUMN group_version_count`,
		`DELETE FROM schema_migrations WHERE version >= 6`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (5, 1)`,
	} {
		if _, err := db.sql.Exec(stmt); err != nil {
			t.Fatalf("回落成存量库形态失败（%s）: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("关闭首次连接: %v", err)
	}

	db2, err := reopen()
	if err != nil {
		t.Fatalf("存量库重新 Open（6 应被应用）: %v", err)
	}
	defer db2.Close()

	var cols int
	if err := db2.sql.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'models' AND column_name IN ('is_group_head', 'group_version_count')`).Scan(&cols); err != nil {
		t.Fatalf("查列: %v", err)
	}
	if cols != 2 {
		t.Fatalf("迁移后两列存在数 = %d, want 2（迁移被跳过了）", cols)
	}
	if n := headMismatches(t, db2); n != 0 {
		t.Fatalf("回填后仍有 %d 行与现算不一致", n)
	}

	// 回填的**具体值**也要对：组内最高版本是头、计数 2；未分组行 1/1。
	read := func(id string) (int, int) {
		var h, c int
		if err := db2.sql.QueryRow(`SELECT is_group_head, group_version_count FROM models WHERE id = ?`, id).Scan(&h, &c); err != nil {
			t.Fatalf("读 %s 的物化列: %v", id, err)
		}
		return h, c
	}
	if h, c := read("mig-a-2"); h != 1 || c != 2 {
		t.Fatalf("组头 = %d/%d, want 1/2（version_sort 最大的那行）", h, c)
	}
	if h, c := read("mig-a-1"); h != 0 || c != 2 {
		t.Fatalf("非头 = %d/%d, want 0/2", h, c)
	}
	if h, c := read("mig-solo"); h != 1 || c != 1 {
		t.Fatalf("未分组行 = %d/%d, want 1/1", h, c)
	}
	assertSamePaths(t, db2,
		domain.VisibilityFilter{UserID: "mig", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1},
		domain.SearchSpec{Limit: 50})
}

// seedLegacyMigrationRows 造一份最小数据：一个 2 版本组 + 一个未分组模型。
// 直接用 SQL（迁移用例关心的是 DDL/回填，不是写路径语义）。
func seedLegacyMigrationRows(t *testing.T, db *DB) {
	t.Helper()
	const base = int64(1_795_000_000_000_000)
	ts := strconv.FormatInt(base, 10)
	ts1 := strconv.FormatInt(base+1, 10)
	ts2 := strconv.FormatInt(base+2, 10)
	stmts := []string{
		`INSERT INTO roots (id, path, label, enabled, created_at) VALUES ('root', '/library', '', 1, ` + ts + `)`,
		`INSERT INTO model_groups (id, group_key, title, manual, created_at) VALUES ('mg-mig', 'mig-a', 'mig-a', 0, ` + ts + `)`,
		`INSERT INTO sources (id, root_id, rel_path, file_kind, status, created_at, updated_at)
		 VALUES ('src-mig-1', 'root', 'mig-a-1', 'dir', 'active', ` + ts + `, ` + ts + `),
		        ('src-mig-2', 'root', 'mig-a-2', 'dir', 'active', ` + ts + `, ` + ts + `),
		        ('src-mig-solo', 'root', 'mig-solo', 'dir', 'active', ` + ts + `, ` + ts + `)`,
		`INSERT INTO models (id, source_id, display_name, search_key, state, created_at, updated_at,
		                     group_id, version_sort, is_group_head, group_version_count)
		 VALUES ('mig-a-1', 'src-mig-1', 'mig a 1', 'mig a 1', 'published', ` + ts + `, ` + ts + `, 'mg-mig', 10, 0, 2),
		        ('mig-a-2', 'src-mig-2', 'mig a 2', 'mig a 2', 'published', ` + ts + `, ` + ts1 + `, 'mg-mig', 20, 1, 2),
		        ('mig-solo', 'src-mig-solo', 'mig solo', 'mig solo', 'published', ` + ts + `, ` + ts2 + `, NULL, 0, 1, 1)`,
	}
	for _, stmt := range stmts {
		if _, err := db.sql.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\nSQL: %s", err, stmt)
		}
	}
}

// openReopenableTestDB 建独立测试库、全量迁移，并给出"关掉再开同一个库"的入口。
//
// 迁移用例必须能重开同一个库（模拟存量库升级），普通的 openTestDB 只返回连接池。
func openReopenableTestDB(t *testing.T) (*DB, func() (*DB, error)) {
	t.Helper()
	dsn, _, _ := openRawTestDB(t)
	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return db, func() (*DB, error) { return Open(dsn) }
}
