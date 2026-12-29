package mariadb

// 本文件是"检索热路径"的基准：把 SearchVisible / facets 拆开量，避免只能看到"整条请求"。
//
// 用哪些库：默认 `ysmcloset_bench`（50k 模型 / 25k 组 / 0% 受限），可用
// YSMCLOSET_BENCH_DSN_50K 指到别的基准库。库里没有数据时 b.Skip —— 基准不该自己造数据，
// 数据集由 cmd/ysmcloset-bench gen 生成（同一份数据才可比）。

import (
	"context"
	"os"
	"testing"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func openSearchBench(b *testing.B) *DB {
	b.Helper()
	dsn := os.Getenv("YSMCLOSET_BENCH_DSN_50K")
	if dsn == "" {
		base := os.Getenv("YSMCLOSET_DB_DSN")
		if base == "" {
			b.Skip("需要 MariaDB：先 . scripts/env.sh && . scripts/ci-local-mariadb.sh")
		}
		cfg, err := mysqldrv.ParseDSN(base)
		if err != nil {
			b.Fatalf("parse YSMCLOSET_DB_DSN: %v", err)
		}
		cfg.DBName = "ysmcloset_bench"
		dsn = cfg.FormatDSN()
	}
	db, err := Open(dsn)
	if err != nil {
		b.Skipf("打开基准库失败（先跑 ysmcloset-bench gen）: %v", err)
	}
	return db
}

func benchVisibility() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "bench",
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{"grp-trusted", "grp-other"},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
}

func BenchmarkSearchVisible50k(b *testing.B) {
	db := openSearchBench(b)
	defer db.Close()
	ctx := context.Background()
	vis := benchVisibility()

	for _, c := range []struct {
		name string
		spec domain.SearchSpec
	}{
		{"无筛选首页", domain.SearchSpec{Limit: 24}},
		{"无筛选第100页", domain.SearchSpec{Limit: 24, After: &domain.CursorPosition{UpdatedAtMicro: 1, ModelID: "x"}}},
	} {
		c := c
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
					_, err := tx.Models().SearchVisible(ctx, vis, c.spec)
					return err
				}); err != nil {
					b.Fatalf("SearchVisible: %v", err)
				}
			}
		})
	}
}

// BenchmarkFacets50k 把分面单独量：它是冷请求里最贵的一段，必须能脱离整条请求观察。
func BenchmarkFacets50k(b *testing.B) {
	db := openSearchBench(b)
	defer db.Close()
	ctx := context.Background()
	vis := benchVisibility()
	spec := domain.SearchSpec{Limit: 24}

	b.Run("facets_默认路径", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				repo := tx.Models().(*modelRepo)
				repo.noGroupHead = true // 强制原 SQL 路径（对照）
				_, err := repo.facets(ctx, vis, spec)
				return err
			}); err != nil {
				b.Fatalf("facets: %v", err)
			}
		}
	})
	b.Run("facets_代表集合单遍", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				repo := tx.Models().(*modelRepo)
				_, _, err := repo.facetsFromRepresentatives(ctx, vis, spec, domain.FacetTypes)
				return err
			}); err != nil {
				b.Fatalf("facetsFromRepresentatives: %v", err)
			}
		}
	})
}
