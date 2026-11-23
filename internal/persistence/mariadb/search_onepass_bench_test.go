package mariadb

// 本文件是设计稿 §13.4 的**性能对照**工具：在已保留的 20k 模型 / 10k 组（group-size=2）
// 基准库上，同进程比较「写后第一个请求」的重建成本：
//
//	改前（§10+§11）：ListRepresentativeIDs + FacetsVisible —— 两条 SQL 各扫一遍可见集；
//	改后（§13）    ：ListRepresentativeIDs + TagsForModels + app.FacetsFromTags。
//
// 它是 Benchmark 而不是 Test：耗时与机器状态相关，不该进 CI 的通过/失败判定；
// 手动跑法（库不在就 Skip）：
//
//	. scripts/env.sh && . scripts/ci-local-mariadb.sh
//	go test ./internal/persistence/mariadb/ -run '^$' -bench 'FacetOnlyRebuild20k' -count=1 -benchtime=3x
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

// BenchmarkFacetOnlyRebuild20k 报两段数字：
//
//   - 分面那一段（§13 唯一改动的地方）：FacetsVisible vs TagsForModels+Go 聚合；
//   - 整次重建（写后第一个请求真正付的）：再各自加上同一份 ListRepresentativeIDs。
//
// 快照聚合两条路径完全相同，单独跑一遍是为了让"整次"的差值可以归因。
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
	// 都授权给被测主体，于是 20k 行没有一行因为 ACL 被挡：量的是"扫完整可见集"的成本，
	// 而不是某次数据分布下偶然裁剪后的成本。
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
	// 单遍分面：批量取标签 + 应用层聚合（与 app.facetsFor 的两步逐字对应）。
	facetOnePass := func(ids []domain.ModelID) domain.Facets {
		var out domain.Facets
		if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			tags, err := tx.Models().TagsForModels(ctx, ids)
			if err != nil {
				return err
			}
			out = app.FacetsFromTags(ids, tags)
			return nil
		}); err != nil {
			b.Fatalf("TagsForModels: %v", err)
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
	want, got := facetSQL(), facetOnePass(ids)
	if !reflect.DeepEqual(want, got) {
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
	b.Run("分面_改后（TagsForModels+聚合）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = facetOnePass(ids)
		}
	})
	// 把"改后"拆成两段：取标签的 SQL（含 10 次分批往返与 5 万行行扫描）与 Go 聚合。
	// 只有拆开才知道优化该往哪边使劲（分批大小 / 聚合的数据结构）。
	b.Run("分面_改后_仅取标签SQL", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				_, err := tx.Models().TagsForModels(ctx, ids)
				return err
			}); err != nil {
				b.Fatalf("TagsForModels: %v", err)
			}
		}
	})
	var preFetched map[domain.ModelID][]domain.Tag
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		var err error
		preFetched, err = tx.Models().TagsForModels(ctx, ids)
		return err
	}); err != nil {
		b.Fatalf("TagsForModels: %v", err)
	}
	b.Run("分面_改后_仅Go聚合", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = app.FacetsFromTags(ids, preFetched)
		}
	})
	// 对照组：同一批 id、同一条 SQL 但**带上列表路径的 ORDER BY**。§13 的端口契约把这个
	// 排序去掉了（分面与顺序无关），这条对照就是"为什么必须去掉"的证据（filesort 的代价）。
	b.Run("分面_改后_取标签若带ORDER BY（对照）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, atx app.Tx) error {
				mtx, ok := atx.(*tx)
				if !ok {
					b.Fatalf("unexpected Tx implementation %T", atx)
				}
				_, err := (&modelRepo{q: mtx.q}).scanTagsForModels(ctx, ids, true)
				return err
			}); err != nil {
				b.Fatalf("scanTagsForModels(ordered): %v", err)
			}
		}
	})
	// 只扫行、不建 map：把"驱动 + 网络 + 行解析"与"按 id 分组的切片"分开，
	// 好回答"单遍的瓶颈到底是 SQL 还是 Go 侧物化"（报告里的顾虑引用了这组数字）。
	b.Run("分面_改后_仅扫描行不建map", func(b *testing.B) {
		b.ReportAllocs()
		query := `SELECT mt.model_id, t.id, t.type, t.name, t.canonical
		          FROM model_tags mt JOIN tags t ON t.id = mt.tag_id
		          WHERE mt.model_id IN (` + placeholders(len(ids)) + `)`
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, atx app.Tx) error {
				mtx, ok := atx.(*tx)
				if !ok {
					b.Fatalf("unexpected Tx implementation %T", atx)
				}
				rows, err := mtx.q.QueryContext(ctx, query, idArgs(ids)...)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var (
						modelID domain.ModelID
						t       domain.Tag
					)
					if err := rows.Scan(&modelID, &t.ID, &t.Type, &t.Name, &t.Canonical); err != nil {
						return err
					}
				}
				return rows.Err()
			}); err != nil {
				b.Fatalf("scan tags: %v", err)
			}
		}
	})
	b.Run("重建_改前（快照+分面SQL）", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = listIDs()
			_ = facetSQL()
		}
	})
	b.Run("重建_改后（快照+标签+聚合）", func(b *testing.B) {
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
