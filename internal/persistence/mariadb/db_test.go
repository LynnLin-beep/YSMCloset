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
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 测试环境约定（与 scripts/ci.sh、CI workflow 一致）：
//
//	YSMCLOSET_DB_DSN        普通用户 DSN，形如 ysmcloset:ysmcloset@unix(<sock>)/ysmcloset?...
//	YSMCLOSET_DB_ADMIN_DSN  管理员 DSN，形如 root@unix(<sock>)/?...（仅本机 socket）
//
// 每个测试用独立库 ysmcloset_t_<随机>：用管理员连接建库、把普通 DSN 的库名替换掉，
// 结束时 DROP。数据库不可达一律 t.Fatalf（不静默 skip），否则「本机没起库」会
// 伪装成「持久层没问题」。
func testDSNs(t *testing.T) (userDSN, adminDSN string) {
	t.Helper()
	userDSN = os.Getenv("YSMCLOSET_DB_DSN")
	adminDSN = os.Getenv("YSMCLOSET_DB_ADMIN_DSN")
	if userDSN == "" || adminDSN == "" {
		t.Fatalf("需要 MariaDB：先跑 scripts/mariadb.sh start && scripts/mariadb.sh initdb，并设置 YSMCLOSET_DB_DSN/YSMCLOSET_DB_ADMIN_DSN")
	}
	return userDSN, adminDSN
}

// uniqueDBName 生成一次性的测试库名（长度远小于 MariaDB 的 64 字符上限）。
func uniqueDBName() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("mariadb tests: crypto/rand: " + err.Error())
	}
	return "ysmcloset_t_" + hex.EncodeToString(b[:])
}

// adminPool 用管理员 DSN 连接（库名为空：可以 CREATE/DROP DATABASE）。
func adminPool(t *testing.T, adminDSN string) *sql.DB {
	t.Helper()
	cfg, err := mysql.ParseDSN(adminDSN)
	if err != nil {
		t.Fatalf("parse YSMCLOSET_DB_ADMIN_DSN: %v", err)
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
// 之所以要 GRANT：CI 里的普通用户通常只有 `ysmcloset.*` 的权限（没有建库权限，也没有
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
		t.Fatalf("parse YSMCLOSET_DB_DSN: %v", err)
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

// ---- 事务级死锁重试 ---------------------------------------------------------
//
// 为什么要单测驱动器而不是只测集成：真实两连接死锁在 CI 里不稳定，但「什么时候
// 该重试、重试几次、什么时候不该重试」是纯逻辑，必须能廉价地反复验证。

// deadlockErr 造一个与驱动真实错误同形的死锁错误（1213）。
func deadlockErr() error {
	return &mysql.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock"}
}

// lockWaitTimeoutErr 造一个锁等待超时错误（1205），与 1213 同一类可重试错误。
func lockWaitTimeoutErr() error {
	return &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded; try restarting transaction"}
}

// TestRetryTxSucceedsOnFirstAttempt 钉住正常路径：只跑一次，不做任何退避。
func TestRetryTxSucceedsOnFirstAttempt(t *testing.T) {
	calls, backoffs := 0, 0
	err := retryTx(3, func(int) time.Duration { backoffs++; return 0 }, context.Background(), func() error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("retryTx err = %v, want nil", err)
	}
	if calls != 1 {
		t.Fatalf("fn calls = %d, want 1", calls)
	}
	if backoffs != 0 {
		t.Fatalf("backoff calls = %d, want 0 (成功时不该退避)", backoffs)
	}
}

// TestRetryTxRetriesDeadlockThenSucceeds 钉住核心行为：前两次 1213、第三次成功
// → fn 跑 3 次、返回 nil，且两次退避都发生了。
func TestRetryTxRetriesDeadlockThenSucceeds(t *testing.T) {
	calls := 0
	var delays []int
	err := retryTx(3, func(retry int) time.Duration {
		delays = append(delays, retry)
		return 0
	}, context.Background(), func() error {
		calls++
		if calls <= 2 {
			return deadlockErr()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryTx err = %v, want nil", err)
	}
	if calls != 3 {
		t.Fatalf("fn calls = %d, want 3", calls)
	}
	if len(delays) != 2 || delays[0] != 1 || delays[1] != 2 {
		t.Fatalf("backoff retry indices = %v, want [1 2]", delays)
	}
}

// TestRetryTxGivesUpAfterAttempts 钉住上界：三次都 1213 → 返回最后一次错误、
// 恰好尝试 attempts 次（不能无限重试）。
func TestRetryTxGivesUpAfterAttempts(t *testing.T) {
	calls := 0
	err := retryTx(3, func(int) time.Duration { return 0 }, context.Background(), func() error {
		calls++
		if calls == 3 {
			return lockWaitTimeoutErr() // 最后一次换成 1205：返回的必须是「最后一次」的错误
		}
		return deadlockErr()
	})
	if calls != 3 {
		t.Fatalf("fn calls = %d, want 3", calls)
	}
	if mysqlErrCode(err) != 1205 {
		t.Fatalf("retryTx err = %v (code %d), want last error 1205", err, mysqlErrCode(err))
	}
}

// TestRetryTxReturnsNonDeadlockImmediately 钉住「确定性失败不重试」：普通错误
// 立即返回，避免把业务错误放大成慢速重试。
func TestRetryTxReturnsNonDeadlockImmediately(t *testing.T) {
	want := errors.New("boom")
	calls, backoffs := 0, 0
	err := retryTx(3, func(int) time.Duration { backoffs++; return 0 }, context.Background(), func() error {
		calls++
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("retryTx err = %v, want %v", err, want)
	}
	if calls != 1 {
		t.Fatalf("fn calls = %d, want 1", calls)
	}
	if backoffs != 0 {
		t.Fatalf("backoff calls = %d, want 0", backoffs)
	}
}

// TestRetryTxStopsOnContextCancel 钉住取消语义：ctx 已取消时不再重试，
// 立即把死锁错误交回调用方（而不是吞掉它换成 ctx.Err）。
func TestRetryTxStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls, backoffs := 0, 0
	err := retryTx(3, func(int) time.Duration { backoffs++; return 0 }, ctx, func() error {
		calls++
		return deadlockErr()
	})
	if mysqlErrCode(err) != 1213 {
		t.Fatalf("retryTx err = %v (code %d), want deadlock 1213", err, mysqlErrCode(err))
	}
	if calls != 1 {
		t.Fatalf("fn calls = %d, want 1（取消后不得再试）", calls)
	}
	if backoffs != 0 {
		t.Fatalf("backoff calls = %d, want 0", backoffs)
	}
}

// TestWithTxRetriesWholeTransactionOnDeadlock 是事务级重试的集成用例：
// fn 首次写入后返回伪造的 1213，WithTx 必须重开事务重跑整个 fn，第二次正常提交。
//
// 用「首次也真的写一行、且两次写同一个主键/唯一路径」来同时钉住两件事：
//   - 重试真的发生了（fn 被调用 2 次，且第二次没有撞 1062 —— 说明第一次的事务
//     确实回滚了，行没留下来）；
//   - 最终数据真的落库（库里恰好 1 行）。
//
// 不依赖两条连接制造真死锁：真死锁在 CI 里不稳定，而「1213 之后整事务重跑」
// 才是本层要保证的行为（死锁检测本身是 InnoDB 的职责）。
func TestWithTxRetriesWholeTransactionOnDeadlock(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	calls := 0
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		calls++
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root-retry", Path: "/retry", CreatedAt: testNow}); err != nil {
			return err
		}
		if calls == 1 {
			return deadlockErr()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	if calls != 2 {
		t.Fatalf("fn calls = %d, want 2（1213 后必须重跑整个事务）", calls)
	}

	// 首次尝试的那一行必须随回滚消失，最终库里有且只有一行。
	var rows int
	if err := db.sql.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM roots WHERE id = 'root-retry'`).Scan(&rows); err != nil {
		t.Fatalf("count roots: %v", err)
	}
	if rows != 1 {
		t.Fatalf("roots rows = %d, want 1（首次尝试必须已整体回滚）", rows)
	}
	var path string
	if err := db.sql.QueryRowContext(ctx,
		`SELECT path FROM roots WHERE id = 'root-retry'`).Scan(&path); err != nil {
		t.Fatalf("select root path: %v", err)
	}
	if path != "/retry" {
		t.Fatalf("root path = %q, want /retry", path)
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
