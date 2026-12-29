package perf

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 本文件负责「一次生成一个干净的基准库」：性能数字只有在全新库、无碎片、
// 统计信息刚建立时才有可比性。这里不依赖 tests/testdb（那个包绑定 *testing.T），
// 但保持同一套做法：root 建库 + 授权给普通用户，DSN 只换库名。

// Provision 删除并重建名为 name 的库，授权给 dsn 里的用户，返回指向该库的 DSN。
//
// adminDSN 需要 CREATE/DROP DATABASE 与 GRANT 权限（scripts/ci-local-mariadb.sh
// 导出的 YSMCLOSET_DB_ADMIN_DSN 满足）。dsn 是普通业务的 DSN（YSMCLOSET_DB_DSN）。
func Provision(ctx context.Context, adminDSN, dsn, name string) (string, error) {
	if err := ValidateDBName(name); err != nil {
		return "", err
	}
	user, host, err := userHost(dsn)
	if err != nil {
		return "", err
	}
	admin, err := sql.Open("mysql", adminDSN)
	if err != nil {
		return "", fmt.Errorf("perf: open admin: %w", err)
	}
	defer admin.Close()
	if err := admin.PingContext(ctx); err != nil {
		return "", fmt.Errorf("perf: ping admin（MariaDB 是否已启动？）: %w", err)
	}

	stmts := []string{
		"DROP DATABASE IF EXISTS `" + name + "`",
		"CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin",
		"GRANT ALL PRIVILEGES ON `" + name + "`.* TO " + quote(user) + "@" + quote(host),
		"FLUSH PRIVILEGES",
	}
	for _, stmt := range stmts {
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			return "", fmt.Errorf("perf: %s: %w", stmt, err)
		}
	}
	return ReplaceDatabase(dsn, name), nil
}

// Drop 删除基准库（可选清理；默认保留以便复现时直接查 EXPLAIN）。
func Drop(ctx context.Context, adminDSN, name string) error {
	if err := ValidateDBName(name); err != nil {
		return err
	}
	admin, err := sql.Open("mysql", adminDSN)
	if err != nil {
		return fmt.Errorf("perf: open admin: %w", err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "DROP DATABASE IF EXISTS `"+name+"`"); err != nil {
		return fmt.Errorf("perf: drop database %s: %w", name, err)
	}
	return nil
}

// ValidateDBName 只允许基准库名前缀，避免把 Provision 用成「误删生产库」。
func ValidateDBName(name string) error {
	if !strings.HasPrefix(name, "ysmcloset_bench") {
		return fmt.Errorf("perf: 库名必须以 ysmcloset_bench 开头（当前 %q），防止误删非基准库", name)
	}
	if strings.ContainsAny(name, "`\"' ;") {
		return fmt.Errorf("perf: 库名含非法字符: %q", name)
	}
	return nil
}

// ReplaceDatabase 把 DSN 的库名替换为 name，保留其余参数。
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

// userHost 返回服务器侧看到的用户名与主机（unix socket 一律是 localhost）。
func userHost(dsn string) (user, host string, err error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return "", "", fmt.Errorf("perf: 解析 DSN: %w", err)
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
		return "", "", fmt.Errorf("perf: DSN 缺少用户名")
	}
	return cfg.User, host, nil
}

func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// TableStat 是一张表在基准库中的物理规模。
type TableStat struct {
	Table      string
	Rows       int64
	DataBytes  int64
	IndexBytes int64
}

// TableStats 读取 information_schema 的行数与体积估算（报告里给出数据规模证据）。
func TableStats(ctx context.Context, dsn string, tables []string) ([]TableStat, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("perf: open: %w", err)
	}
	defer db.Close()
	out := make([]TableStat, 0, len(tables))
	for _, t := range tables {
		var st TableStat
		st.Table = t
		var rows, data, idx sql.NullInt64
		err := db.QueryRowContext(ctx,
			`SELECT TABLE_ROWS, DATA_LENGTH, INDEX_LENGTH FROM information_schema.TABLES
			 WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, t).Scan(&rows, &data, &idx)
		if err != nil {
			return nil, fmt.Errorf("perf: table stats %s: %w", t, err)
		}
		st.Rows, st.DataBytes, st.IndexBytes = rows.Int64, data.Int64, idx.Int64
		out = append(out, st)
	}
	return out, nil
}

// Count 返回单表精确行数（information_schema 对 InnoDB 是估算值）。
func Count(ctx context.Context, dsn, table string) (int64, error) {
	return CountQuery(ctx, dsn, "SELECT COUNT(*) FROM `"+table+"`")
}

// CountQuery 执行一条返回单个整数的查询（COUNT(*) 口径的证据都用它取）。
func CountQuery(ctx context.Context, dsn, query string) (int64, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return 0, fmt.Errorf("perf: open: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var n int64
	if err := db.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, fmt.Errorf("perf: %s: %w", query, err)
	}
	return n, nil
}

// AnalyzeTables 刷新表的优化器统计信息（ANALYZE TABLE）。
//
// 为什么基准工具必须做这件事：优化器的连接顺序完全由索引统计决定，而 InnoDB 的
// 持久化统计只按"变更超过 10%"自动重算。刚灌完 5 万行的库因此可能带着**灌数过程中**
// 的旧统计跑测量，实测表现是收敛查询被选成「按标签扫 model_tags + BNL 撞分组派生表」
// 的坏计划（2k 有组库：393 ms → ANALYZE 后 29 ms，同一份数据、同一条 SQL）。
// 那测到的是统计缺失，不是算法成本——两者要分开，否则报告会给出错误的瓶颈。
//
// 生产同样需要这一步（批量导入后 ANALYZE），所以它不是"对基准库的特殊照顾"。
func AnalyzeTables(ctx context.Context, dsn string, tables ...string) error {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("perf: open: %w", err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for _, t := range tables {
		if _, err := db.ExecContext(ctx, "ANALYZE TABLE `"+t+"`"); err != nil {
			return fmt.Errorf("perf: ANALYZE TABLE %s: %w", t, err)
		}
	}
	return nil
}
