package mariadb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 测试环境约定（与 scripts/ci.sh、CI workflow 一致）：
//
//	YMM_DB_DSN        普通用户 DSN，形如 ymm:ymm@unix(<sock>)/ymm?...
//	YMM_DB_ADMIN_DSN  管理员 DSN，形如 root@unix(<sock>)/?...（仅本机 socket）
//
// 每个测试用独立库 ymm_t_<随机>：用管理员连接建库、把普通 DSN 的库名替换掉，
// 结束时 DROP。数据库不可达一律 t.Fatalf（不静默 skip），否则「本机没起库」会
// 伪装成「持久层没问题」。
func testDSNs(t *testing.T) (userDSN, adminDSN string) {
	t.Helper()
	userDSN = os.Getenv("YMM_DB_DSN")
	adminDSN = os.Getenv("YMM_DB_ADMIN_DSN")
	if userDSN == "" || adminDSN == "" {
		t.Fatalf("需要 MariaDB：先跑 scripts/mariadb.sh start && scripts/mariadb.sh initdb，并设置 YMM_DB_DSN/YMM_DB_ADMIN_DSN")
	}
	return userDSN, adminDSN
}

// uniqueDBName 生成一次性的测试库名（长度远小于 MariaDB 的 64 字符上限）。
func uniqueDBName() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("mariadb tests: crypto/rand: " + err.Error())
	}
	return "ymm_t_" + hex.EncodeToString(b[:])
}

// adminPool 用管理员 DSN 连接（库名为空：可以 CREATE/DROP DATABASE）。
func adminPool(t *testing.T, adminDSN string) *sql.DB {
	t.Helper()
	cfg, err := mysql.ParseDSN(adminDSN)
	if err != nil {
		t.Fatalf("parse YMM_DB_ADMIN_DSN: %v", err)
	}
	pool, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	if err := pool.Ping(); err != nil {
		_ = pool.Close()
		t.Fatalf("ping admin connection（MariaDB 是否已启动？）: %v", err)
	}
	return pool
}

// createTestDB 用管理员连接建一个独立的库，并把库权限授予普通用户。
//
// 之所以要 GRANT：CI 里的普通用户通常只有 `ymm.*` 的权限（没有建库权限，也没有
// 新库的访问权）。管理员连接负责建库与授权，被测代码仍然用普通 DSN 连库，
// 保证测试覆盖的是生产用的那套权限。
func createTestDB(t *testing.T, admin *sql.DB, name, userDSN string) {
	t.Helper()
	if _, err := admin.Exec(`CREATE DATABASE ` + quoteIdent(name) +
		` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	user, host := dsnUserHost(t, userDSN)
	if _, err := admin.Exec(`GRANT ALL PRIVILEGES ON ` + quoteIdent(name) +
		`.* TO ` + quoteSQLString(user) + `@` + quoteSQLString(host)); err != nil {
		t.Fatalf("grant privileges on %s to %s@%s: %v", name, user, host, err)
	}
}

// dropTestDB 收回授权并删除测试库。
func dropTestDB(t *testing.T, admin *sql.DB, name, userDSN string) {
	t.Helper()
	user, host := dsnUserHost(t, userDSN)
	// 授权行不随 DROP DATABASE 消失，先收回免得 mysql.db 越积越多；失败不影响结论。
	_, _ = admin.Exec(`REVOKE ALL PRIVILEGES ON ` + quoteIdent(name) +
		`.* FROM ` + quoteSQLString(user) + `@` + quoteSQLString(host))
	if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + quoteIdent(name)); err != nil {
		t.Errorf("drop database %s: %v", name, err)
	}
}

// dsnUserHost 从 DSN 取出「服务器看到的」用户与主机。
//
// unix socket 连接在服务器侧一律是 'localhost'；TCP 连接用地址里的主机名。
func dsnUserHost(t *testing.T, dsn string) (user, host string) {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	host = "localhost"
	if cfg.Net != "unix" && cfg.Net != "" {
		if h, _, splitErr := net.SplitHostPort(cfg.Addr); splitErr == nil {
			host = h
		} else {
			host = cfg.Addr
		}
	}
	return cfg.User, host
}

// quoteIdent 反引号转义标识符（测试库名由本文件生成，不含反引号）。
func quoteIdent(name string) string { return "`" + name + "`" }

// quoteSQLString 生成 MariaDB 字符串字面量（用户名/主机名来自 DSN）。
func quoteSQLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `''`)
	return "'" + s + "'"
}

// dsnForDB 把普通用户 DSN 的库名替换成测试库名。
func dsnForDB(t *testing.T, userDSN, dbName string) string {
	t.Helper()
	cfg, err := mysql.ParseDSN(userDSN)
	if err != nil {
		t.Fatalf("parse YMM_DB_DSN: %v", err)
	}
	cfg.DBName = dbName
	return cfg.FormatDSN()
}

// openTestDB 建独立库并 Open；测试结束关闭连接池并 DROP 库。
func openTestDB(t *testing.T) *DB {
	t.Helper()
	userDSN, adminDSN := testDSNs(t)
	admin := adminPool(t, adminDSN)
	name := uniqueDBName()
	createTestDB(t, admin, name, userDSN)

	var db *DB
	t.Cleanup(func() {
		if db != nil {
			if err := db.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
		dropTestDB(t, admin, name, userDSN)
		_ = admin.Close()
	})

	db, err := Open(dsnForDB(t, userDSN, name))
	if err != nil {
		t.Fatalf("Open(%s): %v", name, err)
	}
	return db
}

// openRawTestDB 与 openTestDB 相同，但只返回 DSN，供「重复 Open 验证迁移幂等」使用。
func openRawTestDB(t *testing.T) (dsn string, admin *sql.DB, name string) {
	t.Helper()
	userDSN, adminDSN := testDSNs(t)
	admin = adminPool(t, adminDSN)
	name = uniqueDBName()
	createTestDB(t, admin, name, userDSN)
	t.Cleanup(func() {
		dropTestDB(t, admin, name, userDSN)
		_ = admin.Close()
	})
	return dsnForDB(t, userDSN, name), admin, name
}

func TestOpenAppliesSchemaAndPinsSessionSemantics(t *testing.T) {
	db := openTestDB(t)

	// 连接池允许并发（sqlite 版是单写 1 连接；MariaDB 靠行锁与 CAS）。
	if got := db.Stats().MaxOpenConnections; got != maxOpenConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, maxOpenConns)
	}

	// 表级排序规则必须是 utf8mb4_bin（区分大小写、二进制比较）。
	ctx := context.Background()
	var collation string
	if err := db.sql.QueryRowContext(ctx,
		`SELECT table_collation FROM information_schema.tables
		 WHERE table_schema = DATABASE() AND table_name = 'models'`).Scan(&collation); err != nil {
		t.Fatalf("read table collation: %v", err)
	}
	if collation != "utf8mb4_bin" {
		t.Fatalf("models collation = %q, want utf8mb4_bin", collation)
	}
}

func TestPing(t *testing.T) {
	db := openTestDB(t)
	if err := db.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

// TestUnchangedUpdateStillMatches 钉住 ClientFoundRows 语义：把字段设成当前值必须仍然
// 算「匹配」，否则所有「affected==0 ⇒ ErrNotFound」的仓储分支都会误报 404。
func TestUnchangedUpdateStillMatches(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", Enabled: false, CreatedAt: testNow}); err != nil {
			return err
		}
		// 同值 UPDATE：sqlite 返回匹配行数 1，MariaDB 必须一致。
		return tx.Roots().SetEnabled(ctx, "root", false)
	}); err != nil {
		t.Fatalf("unchanged SetEnabled: %v", err)
	}

	// 真的不存在时仍然是 404。
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().SetEnabled(ctx, "root-missing", true)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing root err = %v, want ErrNotFound", err)
	}

	// 再直接核对一次驱动层：同值 UPDATE 的 RowsAffected 必须是 1。
	res, err := db.sql.ExecContext(ctx, `UPDATE roots SET path = path WHERE id = 'root'`)
	if err != nil {
		t.Fatalf("raw no-op update: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("rows affected: %v", err)
	}
	if n != 1 {
		t.Fatalf("RowsAffected of an unchanged UPDATE = %d, want 1 (ClientFoundRows)", n)
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	dsn, _, _ := openRawTestDB(t)
	ctx := context.Background()

	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("no embedded migrations")
	}

	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	assertAppliedMigrations(t, db, len(migrations))
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db.Close()
	assertAppliedMigrations(t, db, len(migrations))

	// 版本号集合必须与迁移文件一一对应，重复启动不得重复应用。
	rows, err := db.sql.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("select versions: %v", err)
	}
	defer rows.Close()
	var got []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	for i, m := range migrations {
		if i >= len(got) || got[i] != m.version {
			t.Fatalf("applied versions = %v, want %v", got, versions(migrations))
		}
	}
}

func TestMigrationVersionsUniqueAndOrdered(t *testing.T) {
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	seen := map[int]bool{}
	for _, m := range migrations {
		if seen[m.version] {
			t.Fatalf("duplicate migration version %d", m.version)
		}
		seen[m.version] = true
		if m.body == "" {
			t.Fatalf("migration %s has empty body", m.name)
		}
		stmts, err := splitStatements(m.body)
		if err != nil {
			t.Fatalf("split %s: %v", m.name, err)
		}
		if len(stmts) == 0 {
			t.Fatalf("migration %s has no statements", m.name)
		}
	}
}

func TestWithTxRejectsNesting(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return db.WithTx(ctx, func(context.Context, app.Tx) error { return nil })
	})
	if err == nil {
		t.Fatal("nested WithTx did not fail")
	}
}

func TestSplitStatements(t *testing.T) {
	body := `-- 注释
CREATE TABLE a (x INT); -- 行尾注释
INSERT INTO a VALUES ('semi;colon');
CREATE TABLE b (y VARCHAR(10) DEFAULT 'it''s');
`
	stmts, err := splitStatements(body)
	if err != nil {
		t.Fatalf("splitStatements: %v", err)
	}
	if len(stmts) != 3 {
		t.Fatalf("statements = %d, want 3: %#v", len(stmts), stmts)
	}
	if want := "INSERT INTO a VALUES ('semi;colon')"; stmts[1] != want {
		t.Fatalf("stmt[1] = %q, want %q", stmts[1], want)
	}
	if _, err := splitStatements("SELECT 'unterminated"); err == nil {
		t.Fatal("unterminated literal did not fail")
	}
}

func assertAppliedMigrations(t *testing.T, db *DB, want int) {
	t.Helper()
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if n != want {
		t.Fatalf("schema_migrations rows = %d, want %d", n, want)
	}
}

func versions(ms []migration) []int {
	out := make([]int, len(ms))
	for i, m := range ms {
		out[i] = m.version
	}
	return out
}
