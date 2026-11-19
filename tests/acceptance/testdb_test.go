package acceptance

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// createTestDatabase 为单个测试创建独立 MariaDB 库并返回它的 DSN。
//
// 为什么每个测试一个库：存储已从 SQLite（每测试一个临时文件）迁到 MariaDB（ADR 0001），
// 若共用一个库，测试之间会通过 catalog_epoch / 唯一索引互相污染，失败信息也会串台。
func createTestDatabase(t *testing.T) string {
	t.Helper()
	adminDSN := os.Getenv("YMM_DB_ADMIN_DSN")
	baseDSN := os.Getenv("YMM_DB_DSN")
	if adminDSN == "" || baseDSN == "" {
		t.Fatalf("需要 MariaDB：先跑 scripts/mariadb.sh start && scripts/mariadb.sh initdb，" +
			"并设置 YMM_DB_DSN / YMM_DB_ADMIN_DSN（可用 . scripts/ci-local-mariadb.sh）")
	}
	cfg, err := mysql.ParseDSN(baseDSN)
	if err != nil {
		t.Fatalf("parse YMM_DB_DSN: %v", err)
	}
	if cfg.User == "" {
		t.Fatal("YMM_DB_DSN 缺少用户名")
	}
	name := fmt.Sprintf("ymm_t_%d_%d", os.Getpid(), rand.Int63())

	admin, err := sql.Open("mysql", adminDSN)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec("CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	// unix socket 连接在服务端一律呈现为 localhost。
	if _, err := admin.Exec("GRANT ALL PRIVILEGES ON `" + name + "`.* TO `" + cfg.User + "`@'localhost'"); err != nil {
		t.Fatalf("grant test database: %v", err)
	}

	t.Cleanup(func() {
		cleaner, cerr := sql.Open("mysql", adminDSN)
		if cerr != nil {
			return
		}
		defer cleaner.Close()
		_, _ = cleaner.Exec("DROP DATABASE IF EXISTS `" + name + "`")
	})

	return replaceDatabaseName(baseDSN, name)
}

// replaceDatabaseName 把 DSN 里的库名替换掉（保留其余参数）。
func replaceDatabaseName(dsn, name string) string {
	// 形如 user:pass@unix(/sock)/dbname?params
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 {
		return dsn
	}
	head, rest := dsn[:slash+1], dsn[slash+1:]
	if i := strings.Index(rest, "?"); i >= 0 {
		return head + name + rest[i:]
	}
	return head + name
}
