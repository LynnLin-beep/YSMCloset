package mariadb

import (
	"context"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 本文件钉住 ADR 0008 的**判据**本身，而不是它的耗时——耗时会被同机其它负载污染，
// 判据不会。两件事：
//
//  1. 退回现算是**可观测**的：`HeadFallbackCount` 必须随"回退集太大"的请求增长。
//     没有它，"物化组头在某类库上悄悄失效"只能靠人怀疑再去量（ADR 0008 的规模悬崖
//     就是这样被发现的，代价是一整轮测量）。
//  2. 判据是**规模不变**的：同一个数据形状（需要补正的组占比相同）在小库与大库上得到
//     同一个结论。这条用 policy 层的纯算术断言（不碰数据库），因此与机器负载完全无关。

// TestGroupHeadFallbackIsCounted：force 一次"回退集太大"，计数必须 +1。
func TestGroupHeadFallbackIsCounted(t *testing.T) {
	db := openTestDB(t)
	// 10 个组、每组 6 版、最高 5 版待审 ⇒ 需要补正的组占 100%。
	seedSyntheticGroups(t, db, 10, 6, 5, "")
	vis := domain.VisibilityFilter{UserID: "anon", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}

	before := db.HeadFallbackCount()
	// smallHCap=3 ⇒ 第一轮就截断 ⇒ 进第二轮 ⇒ 比例 100% > 50% ⇒ 退回现算。
	if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		_, _, _, err := (&modelRepo{
			q: mtx.q, smallHCap: 3, headFallback: mtx.headFallback,
		}).ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs: %v", err)
	}
	if got := db.HeadFallbackCount() - before; got != 1 {
		t.Fatalf("退回现算后 HeadFallbackCount 增量 = %d, want 1（否则运维看不到这个问题）", got)
	}

	// 走快路径的请求不该增加计数：把比例阈值放宽到 100%。
	before = db.HeadFallbackCount()
	if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		_, _, _, err := (&modelRepo{
			q: mtx.q, groupHeadRatio: 100, headFallback: mtx.headFallback,
		}).ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
		return err
	}); err != nil {
		t.Fatalf("ListRepresentativeIDs(ratio=100): %v", err)
	}
	if got := db.HeadFallbackCount() - before; got != 0 {
		t.Fatalf("快路径请求让计数 +%d, want 0（计数只能记真的退回了现算）", got)
	}
}

// TestCorrectionPolicyIsScaleInvariant 断言判据的**规模不变性**（纯算术，不碰数据库）。
//
// 形状：受限比例固定 3%，库规模从 5 万到 50 万（组数 = 模型数 / 2）。
//
//   - 5 万（25,000 组 / 1,500 不匹配行）：第一轮小 H 预算（8,192）就装得下 ⇒ 快路径，
//     连总组数都不用问；
//   - 50 万（250,000 组 / 15,000 行）：第一轮装不下（15,000 > 8,192）⇒ 第二轮把预算放大
//     到 组数+1 之后装得下，且比例 6% < 50% ⇒ **仍然是快路径**。
//     修复前（绝对上限 8,192）这里会永久退回现算——这就是 ADR 0008 要修的东西。
func TestCorrectionPolicyIsScaleInvariant(t *testing.T) {
	for _, tc := range []struct {
		name       string
		models     int
		restricted int // 受限模型数 = 不匹配行数
	}{
		{"5 万 + 3%", 50_000, 1_500},
		{"50 万 + 3%", 500_000, 15_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := tc.models / 2 // 2 个版本一组
			// 第一轮：小 H 预算，与规模无关。
			if fits := tc.restricted <= smallHStructuralCap; fits {
				// 小库：第一轮就装下，不需要总组数、也不需要比例判定。
				if tc.models != 50_000 {
					t.Fatalf("%d 个模型的 %d 行不匹配不该装进小 H 预算 %d",
						tc.models, tc.restricted, smallHStructuralCap)
				}
				return
			}
			// 大库：进第二轮。预算放大到 组数+1，比例按阈值判。
			cap2 := groups + 1
			if tc.restricted > cap2 {
				t.Fatalf("%d 行不匹配超过放大后的预算 %d（那就该退回现算）", tc.restricted, cap2)
			}
			ratio := tc.restricted * 100 / groups
			if ratio > defaultCorrectionRatioPercent {
				t.Fatalf("占比 %d%% > %d%%：这条形状应当退回现算，用例的前提不成立",
					ratio, defaultCorrectionRatioPercent)
			}
			t.Logf("%d 个模型：第一轮截断 → 第二轮预算 %d 行、占比 %d%% ≤ %d%% ⇒ 快路径",
				tc.models, cap2, ratio, defaultCorrectionRatioPercent)
		})
	}

	// 反例：同样的绝对行数，占比超过阈值时必须退回现算（判据不能只看绝对数）。
	{
		groups := 25_000
		restricted := 15_000 // h30 的形状：占比 60% > 50%
		if ratio := restricted * 100 / groups; ratio <= defaultCorrectionRatioPercent {
			t.Fatalf("占比 %d%% 不该 ≤ %d%%", ratio, defaultCorrectionRatioPercent)
		}
	}
}

// TestHeadFallbackCounterSharedAcrossTx：计数器必须是 DB 上**共享**的那一个，
// 而不是每个事务自增自己的副本——否则压测读到的永远是 0（那比没有更糟：看起来"没退化"）。
func TestHeadFallbackCounterSharedAcrossTx(t *testing.T) {
	db := openTestDB(t)
	seedSyntheticGroups(t, db, 6, 6, 5, "") // 6 个组全都要补正
	vis := domain.VisibilityFilter{UserID: "anon", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}

	for i := 0; i < 3; i++ { // 三个独立事务
		if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
			mtx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx implementation %T", atx)
			}
			_, _, _, err := (&modelRepo{
				q: mtx.q, smallHCap: 2, headFallback: mtx.headFallback,
			}).ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
			return err
		}); err != nil {
			t.Fatalf("第 %d 次: %v", i, err)
		}
	}
	if got := db.HeadFallbackCount(); got != 3 {
		t.Fatalf("HeadFallbackCount = %d, want 3（跨事务必须累加到同一个计数器）", got)
	}
}
