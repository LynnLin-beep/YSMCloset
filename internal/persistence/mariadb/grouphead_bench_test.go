package mariadb

// 本文件是设计稿 §14.4 的**性能对照**：在真实的 50k×2 库（50,000 模型 / 25,000 组）上
// 比较「物化组头」与「现算收敛」两条读路径。
//
// 目标是 §14.4 那条线：**写后重建 ≤ 200 ms**。重建 = 代表 id 快照（ListRepresentativeIDs）
// + 分面（§13 的单遍路径：按 id 分批 FacetCountsForModels + MergeFacetCounts）。
// 两条路径的分面完全同源，所以差值可以整段归因到"快照那一遍的全扫聚合"。
//
// 手动跑法（库不在就 Skip；不要在 CI 里当通过/失败断言——耗时与机器状态强相关）：
//
//	. scripts/env.sh && . scripts/ci-local-mariadb.sh
//	go test ./internal/persistence/mariadb/ -run '^$' -bench 'GroupHead' -count=1 -benchtime=5x
//
// 基准库名默认 ymm_bench_50k_g2（round13 生成、group-size=2 的 50k 形态）；
// 用一份**独立副本**（r22）跑，因为 Open 会应用 0005 迁移（新增两列 + 回填），
// 不该改写被其它测量复用的原始数据集。

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// benchDBName50kG2 是 50k 模型 / 25k 组（group-size=2）的基准库。
//
// 默认用 round22 的**副本**而不是原件：原件 schema_migrations 里有一条实验期留下的
// 版本 5（不属于当前迁移集），Open 会据此认为 0005 已应用，于是跳过本次新增两列——
// 测量会在"Unknown column is_group_head"上失败。副本建法见 round22-head-report.md。
// 用 YMM_BENCH_DSN_50K 可以直接指定任何已迁移的 50k 库。
const benchDBName50kG2 = "ymm_bench_50k_g2_r22"

// openBench50k 打开基准库；库不存在时 Skip（不 Fake 一份小数据集：那就不是 §14.4 的口径）。
func openBench50k(b *testing.B) *DB {
	b.Helper()
	dsn := os.Getenv("YMM_BENCH_DSN_50K")
	if dsn == "" {
		base := os.Getenv("YMM_DB_DSN")
		if base == "" {
			b.Skip("需要 MariaDB：先 . scripts/env.sh && . scripts/ci-local-mariadb.sh（或设 YMM_BENCH_DSN_50K）")
		}
		cfg, err := mysql.ParseDSN(base)
		if err != nil {
			b.Fatalf("parse YMM_DB_DSN: %v", err)
		}
		cfg.DBName = benchDBName50kG2
		dsn = cfg.FormatDSN()
	}
	db, err := Open(dsn)
	if err != nil {
		b.Skipf("打开基准库 %s 失败（多半是本机没建过这份数据集）: %v", benchDBName50kG2, err)
	}
	return db
}

// BenchmarkGroupHeadRebuild50k 报"写后重建"的四段数字：
//
//	快照_现算   / 快照_物化   —— ListRepresentativeIDs 两条路径
//	重建_现算   / 重建_物化   —— 快照 + 单遍分面（§13 的 app 路径）
//
// 可见集取"能看到全部受限标签"的主体（50k 行全可见），也就是最坏情况：
// 回退集 H 为 0 行（没有头被挡），但没有一行被 ACL 过滤掉。
func BenchmarkGroupHeadRebuild50k(b *testing.B) {
	db := openBench50k(b)
	defer db.Close()

	ctx := context.Background()
	vis := domain.VisibilityFilter{
		UserID:       "bench",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"grp-trusted", "grp-other"},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
	spec := domain.SearchSpec{}

	listIDs := func(materialized bool) ([]domain.ModelID, []int32) {
		db.SetGroupHead(materialized)
		var ids []domain.ModelID
		var counts []int32
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			ids, counts, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
			return err
		}); err != nil {
			b.Fatalf("ListRepresentativeIDs(materialized=%t): %v", materialized, err)
		}
		db.SetGroupHead(true)
		return ids, counts
	}
	// 单遍分面（§13.2）：按 app.FacetCountBatch 分批在库里聚合，Go 侧只合并——与 app 的
	// searchcache 未命中路径同形。
	facetOnePass := func(ids []domain.ModelID) domain.Facets {
		var out domain.Facets
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			batches := make([][]domain.FacetCount, 0, (len(ids)+app.FacetCountBatch-1)/app.FacetCountBatch)
			for start := 0; start < len(ids); start += app.FacetCountBatch {
				end := start + app.FacetCountBatch
				if end > len(ids) {
					end = len(ids)
				}
				part, err := tx.Models().FacetCountsForModels(ctx, ids[start:end])
				if err != nil {
					return err
				}
				batches = append(batches, part)
			}
			out = app.MergeFacetCounts(batches)
			return nil
		}); err != nil {
			b.Fatalf("单遍分面: %v", err)
		}
		return out
	}

	refIDs, refCounts := listIDs(false)
	matIDs, matCounts := listIDs(true)
	if len(refIDs) == 0 {
		b.Skip("基准库对这份可见集为空，测不了重建成本")
	}
	// 50k 上的等价性证据（小数据集的对照用例之外，再在真实形态上核对一次）。
	if !reflect.DeepEqual(refIDs, matIDs) || !reflect.DeepEqual(refCounts, matCounts) {
		b.Fatalf("50k 基准库上两条快照路径不等：%d/%d 条，前几个 id 现算=%v 物化=%v",
			len(refIDs), len(matIDs), refIDs[:3], matIDs[:3])
	}
	b.Logf("可见集：%d 个代表版本（versionCount 合计 %d）", len(matIDs), sumInt32(matCounts))

	b.Run("快照_现算（collapsedGroupsSQL）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = listIDs(false)
		}
	})
	b.Run("快照_物化（is_group_head）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = listIDs(true)
		}
	})
	b.Run("重建_现算（快照+单遍分面）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ids, _ := listIDs(false)
			_ = facetOnePass(ids)
		}
	})
	b.Run("重建_物化（快照+单遍分面）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ids, _ := listIDs(true)
			_ = facetOnePass(ids)
		}
	})
}

// BenchmarkGroupHeadFilteredRequest50k 量的是"带筛选的请求"在物化路径上的**退化代价**。
//
// 为什么需要单独量：阈值语义是"**不匹配行数** > 512 ⇒ 整条退回现算"。带关键词/分面筛选时，
// "不匹配这个筛选的行"几乎就是全库（50k 行），所以这类请求在分组库上**基本都会退化**——
// 结果正确、路径退回 collapsedGroupsSQL，但会先付一遍"各分支读到 513 行就停"的探测成本。
// 这条基准就是那个探测成本的量级：对比同一请求在 `YMM_GROUP_HEAD=0`（直接现算）下的耗时。
func BenchmarkGroupHeadFilteredRequest50k(b *testing.B) {
	db := openBench50k(b)
	defer db.Close()

	ctx := context.Background()
	vis := domain.VisibilityFilter{
		UserID:       "bench",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"grp-trusted", "grp-other"},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
	list := func(spec domain.SearchSpec, materialized bool) (int, int) {
		db.SetGroupHead(materialized)
		var (
			ids    []domain.ModelID
			counts []int32
		)
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			ids, counts, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
			return err
		}); err != nil {
			b.Fatalf("ListRepresentativeIDs(materialized=%t): %v", materialized, err)
		}
		db.SetGroupHead(true)
		return len(ids), sumInt32(counts)
	}

	cases := []struct {
		name string
		spec domain.SearchSpec
	}{
		// 前缀命中 834 个模型（约 417 组）：够选择性，但不至于全库。
		{"关键词", domain.SearchSpec{PrefixTerms: []string{"miku"}}},
		// 分面命中 1,504 个模型（受限标签 tag-custom-nsfw）。
		{"分面", domain.SearchSpec{Filters: domain.Filters{Custom: []domain.TagID{"tag-custom-nsfw"}}}},
	}
	for _, c := range cases {
		nRef, sumRef := list(c.spec, false)
		nMat, sumMat := list(c.spec, true)
		if nRef != nMat || sumRef != sumMat {
			b.Fatalf("%s: 两条路径不等（%d/%d vs %d/%d）", c.name, nRef, sumRef, nMat, sumMat)
		}
		b.Run(c.name+"_现算（YMM_GROUP_HEAD=0）", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				list(c.spec, false)
			}
		})
		b.Run(c.name+"_物化尝试（必然退化）", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				list(c.spec, true)
			}
		})
	}
}

// benchDBName50kRestricted 是 50k×2、带约 3% 受限数据的库（Fix round 2 的目标形态）：
// 主体不持有受限标签授权的组时，被 ACL 挡掉的头约 736 个——正是"512 上限翻车"的现场。
const benchDBName50kRestricted = "ymm_bench_50k_g2_v9"

// openBench50kRestricted 打开上面那个库；可用 YMM_BENCH_DSN_50K_RESTRICTED 覆盖。
func openBench50kRestricted(b *testing.B) *DB {
	b.Helper()
	dsn := os.Getenv("YMM_BENCH_DSN_50K_RESTRICTED")
	if dsn == "" {
		base := os.Getenv("YMM_DB_DSN")
		if base == "" {
			b.Skip("需要 MariaDB：先 . scripts/env.sh && . scripts/ci-local-mariadb.sh")
		}
		cfg, err := mysql.ParseDSN(base)
		if err != nil {
			b.Fatalf("parse YMM_DB_DSN: %v", err)
		}
		cfg.DBName = benchDBName50kRestricted
		dsn = cfg.FormatDSN()
	}
	db, err := Open(dsn)
	if err != nil {
		b.Skipf("打开基准库 %s 失败（本机没建过这份数据集）: %v", benchDBName50kRestricted, err)
	}
	return db
}

// BenchmarkGroupHeadRestrictedHeads50k 量"目标规模 + 受限头"下的两条路径，并打印
// 回退集 H 的实际大小与 SQL 形状（is_group_head / GROUP BY v.gk 各出现几次），
// 用来证明物化路径在这种形态下**真的生效**（Fix round 2 的核心证据）。
//
// 三个主体：完全无授权组（最坏：H≈2420）、只持有 A 组的授权（H≈1478）、只持有 B 组（H≈996）。
// 三者都远小于默认上限 4096，但在旧的 512 上限下**全部**会翻回现算。
func BenchmarkGroupHeadRestrictedHeads50k(b *testing.B) {
	db := openBench50kRestricted(b)
	defer db.Close()
	ctx := context.Background()
	spec := domain.SearchSpec{}

	subjects := []struct {
		name string
		vis  domain.VisibilityFilter
	}{
		{"主体无授权组", domain.VisibilityFilter{UserID: "anon", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}},
		{"主体持 A 组授权", domain.VisibilityFilter{UserID: "u1", Role: domain.RoleViewer, GroupIDs: []domain.GroupID{"grp-trusted"}, PolicyEpoch: 1, CatalogEpoch: 1}},
		{"主体持 B 组授权", domain.VisibilityFilter{UserID: "u2", Role: domain.RoleViewer, GroupIDs: []domain.GroupID{"grp-other"}, PolicyEpoch: 1, CatalogEpoch: 1}},
	}

	list := func(vis domain.VisibilityFilter, materialized bool) ([]domain.ModelID, []int32) {
		db.SetGroupHead(materialized)
		var (
			ids    []domain.ModelID
			counts []int32
		)
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			ids, counts, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
			return err
		}); err != nil {
			b.Fatalf("ListRepresentativeIDs(materialized=%t): %v", materialized, err)
		}
		db.SetGroupHead(true)
		return ids, counts
	}
	facetOnePass := func(ids []domain.ModelID) domain.Facets {
		var out domain.Facets
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			batches := make([][]domain.FacetCount, 0, (len(ids)+app.FacetCountBatch-1)/app.FacetCountBatch)
			for start := 0; start < len(ids); start += app.FacetCountBatch {
				end := start + app.FacetCountBatch
				if end > len(ids) {
					end = len(ids)
				}
				part, err := tx.Models().FacetCountsForModels(ctx, ids[start:end])
				if err != nil {
					return err
				}
				batches = append(batches, part)
			}
			out = app.MergeFacetCounts(batches)
			return nil
		}); err != nil {
			b.Fatalf("单遍分面: %v", err)
		}
		return out
	}

	for _, s := range subjects {
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			repo := &modelRepo{q: querierOfTx(b, tx)}
			h, exceeded, err := repo.groupHeadCorrections(ctx, s.vis, spec)
			b.Logf("%s：回退集 H = %d 组，exceeded = %t（上限 %d）", s.name, len(h), exceeded, repo.correctionLimit())
			return err
		}); err != nil {
			b.Fatalf("groupHeadCorrections: %v", err)
		}

		refIDs, refCounts := list(s.vis, false)
		matIDs, matCounts := list(s.vis, true)
		if len(refIDs) == 0 {
			continue
		}
		if !reflect.DeepEqual(refIDs, matIDs) || !reflect.DeepEqual(refCounts, matCounts) {
			b.Fatalf("%s：两条路径不等（%d/%d 条）", s.name, len(refIDs), len(matIDs))
		}
		// SQL 形状证据：物化路径只出现 is_group_head，不出现现算分组聚合。
		rec := &recordingQuerier{}
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			rec.querier = querierOfTx(b, tx)
			_, _, _, err := (&modelRepo{q: rec}).ListRepresentativeIDs(ctx, s.vis, spec, 0)
			return err
		}); err != nil {
			b.Fatalf("形状记录: %v", err)
		}
		b.Logf("%s：代表版本 %d 条（versionCount 合计 %d）；形状 is_group_head=%d 次、GROUP BY v.gk=%d 次",
			s.name, len(matIDs), sumInt32(matCounts),
			rec.countMatching(`is_group_head`), rec.countMatching(`GROUP BY v.gk`))

		b.Run(s.name+"/快照_物化", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				list(s.vis, true)
			}
		})
		b.Run(s.name+"/重建_物化（快照+单遍分面）", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ids, _ := list(s.vis, true)
				_ = facetOnePass(ids)
			}
		})
		b.Run(s.name+"/快照_现算（对照）", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				list(s.vis, false)
			}
		})
	}
}

// querierOfTx 取出事务内部的 querier（形状记录用）。
func querierOfTx(b *testing.B, atx app.Tx) querier {
	b.Helper()
	mtx, ok := atx.(*tx)
	if !ok {
		b.Fatalf("unexpected Tx implementation %T", atx)
	}
	return mtx.q
}
