package mariadb

// 本文件是设计稿 §13.4 的**性能对照**工具：在已保留的 20k 模型 / 10k 组（group-size=2）
// 基准库上，同进程比较「写后第一个请求」的重建成本：
//
//	改前（§10+§11）：ListRepresentativeIDs + FacetsVisible —— 两条 SQL 各扫一遍可见集；
//	改后（§13，Fix round 1）：ListRepresentativeIDs + 分批 FacetCountsForModels（聚合在库里）
//	                          + app.MergeFacetCounts（跨批相加 / 排序 / 截断）。
//
// 它是 Benchmark 而不是 Test：耗时与机器状态相关，不该进 CI 的通过/失败判定；
// 手动跑法（库不在就 Skip）：
//
//	. scripts/env.sh && . scripts/ci-local-mariadb.sh
//	go test ./internal/persistence/mariadb/ -run '^$' -bench 'FacetOnlyRebuild20k' -count=1 -benchtime=5x
//
// 为什么用现成的库而不是现建：20k 模型 gen 一次要几十秒到几分钟，而这份数据
// （round13 生成、group-size=2、102,596 条关联）正是 §13 的目标形态；现场重建反而会让
// 两次测量落在不同的数据分布上，失去可比性。

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// benchDBName20kG2 是 round13 生成并保留的基准库（20k 模型 / 10k 组 / 102,596 关联）。
const benchDBName20kG2 = "ymm_bench_20k_g2"

// BenchmarkFacetOnlyRebuild20k 报三段数字：
//
//   - 分面那一段（§13 唯一改动的地方）：FacetsVisible vs 分批聚合+合并；
//   - 单批 / 一条大 IN 的对照：把"批次数"与"tag join"两部分的成本分开；
//   - 整次重建（写后第一个请求真正付的）：再各自加上同一份 ListRepresentativeIDs。
//
// 内存看 B/op 列：改前（搬行）在 20k 上是 ~28 MB/次，改后应该只剩几百 KB（只传计数）。
func BenchmarkFacetOnlyRebuild20k(b *testing.B) {
	dsn := os.Getenv("YMM_BENCH_DSN")
	if dsn == "" {
		base := os.Getenv("YMM_DB_DSN")
		if base == "" {
			b.Skip("需要 MariaDB：先 . scripts/env.sh && . scripts/ci-local-mariadb.sh（或设 YMM_BENCH_DSN）")
		}
		cfg, err := mysql.ParseDSN(base)
		if err != nil {
			b.Fatalf("parse YMM_DB_DSN: %v", err)
		}
		cfg.DBName = benchDBName20kG2
		dsn = cfg.FormatDSN()
	}
	db, err := Open(dsn)
	if err != nil {
		b.Skipf("打开基准库 %s 失败（多半是本机没建过这份数据集）: %v", benchDBName20kG2, err)
	}
	defer db.Close()

	// 两个受限标签（tag-rating-adult 授权给 grp-trusted、tag-custom-nsfw 授权给 grp-other）
	// 都授权给被测主体，于是 20k 行没有一行因为 ACL 被挡：量的是"扫完整可见集"的成本。
	vis := domain.VisibilityFilter{
		UserID:       "bench",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"grp-trusted", "grp-other"},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
	spec := domain.SearchSpec{}
	ctx := context.Background()

	listIDs := func() ([]domain.ModelID, []int32) {
		var ids []domain.ModelID
		var counts []int32
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			ids, counts, _, err = tx.Models().ListRepresentativeIDs(ctx, vis, spec, 0)
			return err
		}); err != nil {
			b.Fatalf("ListRepresentativeIDs: %v", err)
		}
		return ids, counts
	}
	facetSQL := func() domain.Facets {
		var out domain.Facets
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			out, err = tx.Models().FacetsVisible(ctx, vis, spec)
			return err
		}); err != nil {
			b.Fatalf("FacetsVisible: %v", err)
		}
		return out
	}
	// 单遍分面：按 app.FacetCountBatch 分批在库里聚合，Go 侧只合并（与 app.facetsFor 同形）。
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
	// 一条 IN 聚合（不分批）：诊断"批次数"值多少——与分批的差 = 往返/临时表开销。
	facetOneQuery := func(ids []domain.ModelID) domain.Facets {
		var out domain.Facets
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			part, err := tx.Models().FacetCountsForModels(ctx, ids)
			if err != nil {
				return err
			}
			out = app.MergeFacetCounts([][]domain.FacetCount{part})
			return nil
		}); err != nil {
			b.Fatalf("单条聚合: %v", err)
		}
		return out
	}

	ids, counts := listIDs()
	b.Logf("可见集：%d 个代表版本（versionCount 合计 %d）、%d 个标签关联",
		len(ids), sumInt32(counts), len(ids))
	if len(ids) == 0 {
		b.Skip("基准库对这份可见集为空，测不了重建成本")
	}
	// 一次性核对两条路径的产物相同（20k 规模上的等价性证据，与用例层的小数据集互补）。
	want := facetSQL()
	if got := facetOnePass(ids); !reflect.DeepEqual(want, got) {
		b.Fatalf("20k 基准库上两条分面路径不等:\n SQL    = %+v\n onePass = %+v", want, got)
	}

	// 快照聚合（两条路径完全相同的部分）：单独跑，才能把重建总时间的差值归因到分面那一段。
	b.Run("快照聚合（两条路径共有）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = listIDs()
		}
	})
	b.Run("分面_改前（FacetsVisible）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = facetSQL()
		}
	})
	b.Run("分面_改后（分批聚合+合并）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = facetOnePass(ids)
		}
	})
	b.Run("分面_改后_单批聚合SQL", func(b *testing.B) {
		b.ReportAllocs()
		batch := ids
		if len(batch) > app.FacetCountBatch {
			batch = batch[:app.FacetCountBatch]
		}
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				_, err := tx.Models().FacetCountsForModels(ctx, batch)
				return err
			}); err != nil {
				b.Fatalf("单批聚合: %v", err)
			}
		}
	})
	b.Run("分面_改后_一条IN聚合（对照）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = facetOneQuery(ids)
		}
	})
	b.Run("重建_改前（快照+分面SQL）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = listIDs()
			_ = facetSQL()
		}
	})
	b.Run("重建_改后（快照+分批聚合）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ids, _ := listIDs()
			_ = facetOnePass(ids)
		}
	})
}

// sumInt32 把 versionCount 求和（打印规模用）。
func sumInt32(v []int32) int {
	n := 0
	for _, x := range v {
		n += int(x)
	}
	return n
}
