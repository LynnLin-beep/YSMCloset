// Package testdb 为测试提供隔离的 MariaDB 数据库。
//
// 只在测试里使用：包名带测试语义、依赖 *testing.T，不进生产构建路径。
//
// 为什么需要它：存储后端是 MariaDB（docs/adr/0001-storage-mariadb.md），
// 测试不再能「一个临时文件就是一个库」。若多个测试共用一个库，
// catalog_epoch、唯一索引和后台作业会互相污染，失败信息也会串台。
package testdb

import (
	"database/sql"
	"fmt"
	"math/rand"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// Create 创建一个独立的测试库并返回它的 DSN；测试结束自动 DROP 并收回授权。
//
// 需要环境变量 YSMCLOSET_DB_DSN（普通用户）与 YSMCLOSET_DB_ADMIN_DSN（管理员，能建库与授权）。
// 缺失时直接失败而不是跳过——否则「本机没起库」会伪装成「测试通过」。
func Create(t *testing.T) string {
	t.Helper()
	base, admin := dsns(t)
	name := fmt.Sprintf("ysmcloset_t_%d_%d", os.Getpid(), rand.Int63())
	user, host := userHost(t, base)

	adminDB := open(t, admin)
	if _, err := adminDB.Exec("CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		_ = adminDB.Close()
		t.Fatalf("testdb: 建库 %s: %v", name, err)
	}
	if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + name + "`.* TO " +
		quote(user) + "@" + quote(host)); err != nil {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		_ = adminDB.Close()
		t.Fatalf("testdb: 授权 %s@%s: %v", user, host, err)
	}
	_ = adminDB.Close()

	t.Cleanup(func() {
		cleanup, err := sql.Open("mysql", admin)
		if err != nil {
			return
		}
		defer cleanup.Close()
		_, _ = cleanup.Exec("REVOKE ALL PRIVILEGES ON `" + name + "`.* FROM " + quote(user) + "@" + quote(host))
		if _, err := cleanup.Exec("DROP DATABASE IF EXISTS `" + name + "`"); err != nil {
			t.Errorf("testdb: 清理库 %s: %v", name, err)
		}
	})
	return ReplaceDatabase(base, name)
}

// dsns 读取并校验环境变量。
func dsns(t *testing.T) (base, admin string) {
	t.Helper()
	base = strings.TrimSpace(os.Getenv("YSMCLOSET_DB_DSN"))
	admin = strings.TrimSpace(os.Getenv("YSMCLOSET_DB_ADMIN_DSN"))
	if base == "" || admin == "" {
		t.Fatalf("需要 MariaDB：先跑 `scripts/mariadb.sh start && scripts/mariadb.sh initdb`，" +
			"再 `. scripts/ci-local-mariadb.sh`（设置 YSMCLOSET_DB_DSN / YSMCLOSET_DB_ADMIN_DSN）")
	}
	return base, admin
}

func open(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("testdb: open admin: %v", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Fatalf("testdb: ping admin（MariaDB 是否已启动？）: %v", err)
	}
	return db
}

// userHost 返回服务器侧看到的用户名与主机（unix socket 一律是 localhost）。
func userHost(t *testing.T, dsn string) (user, host string) {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("testdb: 解析 YSMCLOSET_DB_DSN: %v", err)
	}
	host = "localhost"
	if cfg.Net != "" && cfg.Net != "unix" {
		if h, _, splitErr := net.SplitHostPort(cfg.Addr); splitErr == nil {
			host = h
		} else {
			host = cfg.Addr
		}
	}
	if cfg.User == "" {
		t.Fatal("testdb: YSMCLOSET_DB_DSN 缺少用户名")
	}
	return cfg.User, host
}

// ReplaceDatabase 把 DSN 里的库名替换为 name（保留其余参数）。
func ReplaceDatabase(dsn, name string) string {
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

func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}
