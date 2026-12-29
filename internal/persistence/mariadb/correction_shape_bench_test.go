package mariadb

// 本文件是「逐组补正」那条 SQL 的**形状对照**（ADR 0009 的取证），不是通过/失败断言。
//
// 症状（2026-11-30/12-02 实测）：|H|=6,500 个组时这条语句只扫 826 行却花 164 ms；
// |H|=13,000 时扫 106,592 行花 141 ms。两个数字差 20 倍的行数、耗时却一样——说明
// 大 H 上**不是扫描在花钱**，而是别的东西（巨型 IN 列表的解析/优化，或可见性谓词的
// 逐行探测）。
//
// 形状：
//
//	A 现状      —— `group_id IN (6,500 个 ?)`，语句文本 ≈420 KB
//	B 临时表    —— H 灌进会话临时表，语句只 JOIN 它（文本 ≈1 KB）
//	C 只计数    —— 与 A 同 WHERE，但只回 COUNT(*)（把"输出/窗口"与"访问"分开）
//
// 实测结论（h15 库、|H|=6,500、安静窗口，ADR 0009）：
//
//	A 现状 104 ms · B 临时表 116 ms · C 只计数 98 ms · D 去可见性谓词 106 ms ·
//	E 覆盖索引 120 ms
//
// 即这 100 ms 就是 **6,500 次索引探测本身**（≈15 µs/组；同机分面批查询也是 ~10 µs/个 id）。
// 窗口函数、语句解析、可见性谓词、索引覆盖度都不是瓶颈。**这条 SQL 不再优化**。
//
// 跑法（库不在就 Skip）：
//
//	. scripts/env.sh && . scripts/ci-local-mariadb.sh
//	YSMCLOSET_BENCH_DSN=$(echo "$YSMCLOSET_DB_DSN" | sed 's#/ysmcloset?#/ysmcloset_bench_h15?#') \
//	  go test ./internal/persistence/mariadb/ -run '^$' \
//	  -bench 'CorrectionShape' -count=1 -benchtime=5x

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func openBenchFromEnv(b *testing.B) *DB {
	b.Helper()
	dsn := os.Getenv("YSMCLOSET_BENCH_DSN")
	if dsn == "" {
		base := os.Getenv("YSMCLOSET_DB_DSN")
		if base == "" {
			b.Skip("需要 MariaDB：. scripts/env.sh && . scripts/ci-local-mariadb.sh，或设 YSMCLOSET_BENCH_DSN")
		}
		cfg, err := mysql.ParseDSN(base)
		if err != nil {
			b.Fatalf("parse YSMCLOSET_DB_DSN: %v", err)
		}
		cfg.DBName = "ysmcloset_bench_h15"
		dsn = cfg.FormatDSN()
	}
	db, err := Open(dsn)
	if err != nil {
		b.Skipf("打开基准库失败（多半没建过这份数据集）: %v", err)
	}
	return db
}

func BenchmarkCorrectionShape(b *testing.B) {
	db := openBenchFromEnv(b)
	defer db.Close()
	ctx := context.Background()

	// 主体：能看到全部受限标签之外的一切（与 perf.AppPrincipal 同形）。
	vis := domain.VisibilityFilter{UserID: "bench-viewer", Role: domain.RoleViewer,
		GroupIDs: []domain.GroupID{domain.GroupID("grp-trusted")}, PolicyEpoch: 1, CatalogEpoch: 1}
	spec := domain.SearchSpec{}

	var (
		h     []string
		where string
		wargs []any
	)
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		repo := &modelRepo{q: querierOfTx(b, tx), smallHCap: 1 << 20, groupHeadRatio: 100}
		var err error
		h, _, err = repo.groupHeadCorrections(ctx, vis, spec)
		where, wargs = searchWhere(vis, spec, nil)
		return err
	}); err != nil {
		b.Fatalf("取回退集: %v", err)
	}
	b.Logf("回退集 |H| = %d 组；可见性谓词 %d 字节", len(h), len(where))
	if len(h) == 0 {
		b.Skip("这份库没有回退集（受限头为 0），换个数据集")
	}

	derived := `SELECT m.id AS id, m.group_id AS gid, m.updated_at AS updated_at,
	                   COUNT(*) OVER (PARTITION BY m.group_id) AS cnt,
	                   ROW_NUMBER() OVER (
	                       PARTITION BY m.group_id
	                       ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC) AS rn` +
		visibleFrom + ` WHERE `

	// A：现状（巨型 IN 列表）。
	b.Run("A_IN列表", func(b *testing.B) {
		q := derived + `m.group_id IN (` + placeholders(len(h)) + `) AND ` + where
		args := append(stringArgs(h), wargs...)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				rows, err := querierOfTx(b, tx).QueryContext(ctx,
					`SELECT t.id, t.gid, t.cnt, t.updated_at FROM (`+q+`) t WHERE t.rn = 1`, args...)
				if err != nil {
					return err
				}
				for rows.Next() {
					var (
						id  domain.ModelID
						gid string
						cnt int
						upd int64
					)
					if err := rows.Scan(&id, &gid, &cnt, &upd); err != nil {
						rows.Close()
						return err
					}
				}
				rows.Close()
				return rows.Err()
			}); err != nil {
				b.Fatalf("A: %v", err)
			}
		}
	})

	// B：临时表（语句文本 ≈1 KB）。
	b.Run("B_临时表", func(b *testing.B) {
		conn, err := db.sql.Conn(ctx)
		if err != nil {
			b.Fatalf("conn: %v", err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `DROP TEMPORARY TABLE IF EXISTS bench_h_ids`); err != nil {
			b.Fatalf("drop: %v", err)
		}
		if _, err := conn.ExecContext(ctx,
			`CREATE TEMPORARY TABLE bench_h_ids (group_id VARCHAR(64) NOT NULL PRIMARY KEY) ENGINE=MEMORY`); err != nil {
			b.Fatalf("create: %v", err)
		}
		const chunk = 2000
		for start := 0; start < len(h); start += chunk {
			end := start + chunk
			if end > len(h) {
				end = len(h)
			}
			q := `INSERT INTO bench_h_ids (group_id) VALUES ` + strings.Repeat("(?),", end-start)
			q = q[:len(q)-1]
			if _, err := conn.ExecContext(ctx, q, stringArgs(h[start:end])...); err != nil {
				b.Fatalf("insert: %v", err)
			}
		}
		q := derived + `m.group_id IN (SELECT group_id FROM bench_h_ids) AND ` + where
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := conn.QueryContext(ctx,
				`SELECT t.id, t.gid, t.cnt, t.updated_at FROM (`+q+`) t WHERE t.rn = 1`, wargs...)
			if err != nil {
				b.Fatalf("B: %v", err)
			}
			for rows.Next() {
				var (
					id  domain.ModelID
					gid string
					cnt int
					upd int64
				)
				if err := rows.Scan(&id, &gid, &cnt, &upd); err != nil {
					rows.Close()
					b.Fatalf("B scan: %v", err)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				b.Fatalf("B err: %v", err)
			}
		}
	})

	// D：去掉可见性谓词（隔离"谓词"本身的代价）。
	b.Run("D_无可见性谓词", func(b *testing.B) {
		q := derived + `m.group_id IN (` + placeholders(len(h)) + `) AND 1 = 1) t`
		args := stringArgs(h)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				rows, err := querierOfTx(b, tx).QueryContext(ctx,
					`SELECT t.id, t.gid, t.cnt, t.updated_at FROM (`+q+` WHERE t.rn = 1`, args...)
				if err != nil {
					return err
				}
				for rows.Next() {
					var (
						id  domain.ModelID
						gid string
						cnt int
						upd int64
					)
					if err := rows.Scan(&id, &gid, &cnt, &upd); err != nil {
						rows.Close()
						return err
					}
				}
				rows.Close()
				return rows.Err()
			}); err != nil {
				b.Fatalf("D: %v", err)
			}
		}
	})

	// C：只计数（隔离"访问 + 谓词"与"窗口 + 输出"）。
	b.Run("C_只计数", func(b *testing.B) {
		q := `SELECT COUNT(*) FROM (` + derived + `m.group_id IN (` + placeholders(len(h)) + `) AND ` +
			where + `) t`
		args := append(stringArgs(h), wargs...)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				var n int
				return querierOfTx(b, tx).QueryRowContext(ctx, q, args...).Scan(&n)
			}); err != nil {
				b.Fatalf("C: %v", err)
			}
		}
	})
}
