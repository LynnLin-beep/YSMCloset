package main

// MariaDB 运维辅助：DSN 解析、逻辑备份/恢复、只读诊断查询。
//
// 设计依据：docs/adr/0001-storage-mariadb.md（存储从 SQLite 迁到 MariaDB）。
// 为什么用 mariadb-dump 而不是自己遍历表：一致性快照（--single-transaction）与
// 字符集/转义处理属于数据库工具的正确职责，不是本项目的核心逻辑。

import (
	"database/sql"

	"errors"
	"fmt"
	_ "github.com/go-sql-driver/mysql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// defaultDSNFromEnv 的键名；与 scripts/mariadb.sh dsn 输出一致。
	envDBDSN   = "YMM_DB_DSN"
	envDumpBin = "YMM_MARIADB_DUMP"
	envClient  = "YMM_MARIADB_CLIENT"
	// repoMariaDBNPrefix 是本仓库自带的 MariaDB（scripts/bootstrap-mariadb.sh 安装）。
	repoMariaDBRoot = ".toolchain/mariadb/root"
)

// resolveDSN 决定用哪个 DSN：显式参数 > 环境变量 > 报错（不猜、不隐式回退）。
func resolveDSN(flagValue string) (string, error) {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv(envDBDSN)); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("需要数据库连接：--db-dsn 或环境变量 %s（可用 scripts/mariadb.sh dsn 生成）", envDBDSN)
}

// findTool 定位 MariaDB 客户端工具：环境变量 > 仓库自带 > PATH。
func findTool(envKey, name string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	if root := os.Getenv("YMM_MARIADB_ROOT"); root != "" {
		cand := filepath.Join(root, "usr/bin", name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	// 仓库自带（开发机）优先于 PATH，避免版本错配。
	if exe, err := os.Executable(); err == nil {
		// bin/ymm → 仓库根
		cand := filepath.Join(filepath.Dir(filepath.Dir(exe)), repoMariaDBRoot, "usr/bin", name)
		if st, statErr := os.Stat(cand); statErr == nil && !st.IsDir() {
			return cand, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到 %s：设置环境变量 %s 或安装 mariadb-client", name, envKey)
}

// toolEnv 让仓库自带的客户端能找到自己的共享库。
func toolEnv(toolPath string) []string {
	env := os.Environ()
	root := filepath.Dir(filepath.Dir(filepath.Dir(toolPath))) // <root>/usr/bin/x → <root>
	libs := strings.Join([]string{
		filepath.Join(root, "usr/lib/x86_64-linux-gnu"),
		filepath.Join(root, "lib/x86_64-linux-gnu"),
	}, ":")
	for _, e := range env {
		if strings.HasPrefix(e, "LD_LIBRARY_PATH=") {
			return append(env, "LD_LIBRARY_PATH="+libs+":"+strings.TrimPrefix(e, "LD_LIBRARY_PATH="))
		}
	}
	return append(env, "LD_LIBRARY_PATH="+libs)
}

// dsnToArgs 把 Go DSN 拆成 mariadb-dump/客户端需要的连接参数。
//
// 支持两种形态：
//
//	user:pass@unix(/path/sock)/dbname?...
//	user:pass@tcp(host:port)/dbname?...
func dsnToArgs(dsn string) (args []string, dbName string, err error) {
	at := strings.LastIndex(dsn, "@")
	if at < 0 {
		return nil, "", errors.New("DSN 缺少 '@'（形如 user:pass@unix(/sock)/db）")
	}
	creds := dsn[:at]
	rest := dsn[at+1:]
	network := ""
	address := ""
	switch {
	case strings.HasPrefix(rest, "unix("):
		end := strings.Index(rest, ")")
		if end < 0 {
			return nil, "", errors.New("DSN 的 unix() 未闭合")
		}
		network, address = "unix", rest[len("unix("):end]
		rest = rest[end+1:]
	case strings.HasPrefix(rest, "tcp("):
		end := strings.Index(rest, ")")
		if end < 0 {
			return nil, "", errors.New("DSN 的 tcp() 未闭合")
		}
		network, address = "tcp", rest[len("tcp("):end]
		rest = rest[end+1:]
	default:
		return nil, "", errors.New("DSN 只支持 unix(...) 或 tcp(...) 网络类型")
	}
	if !strings.HasPrefix(rest, "/") {
		return nil, "", errors.New("DSN 的数据库名必须以 '/' 开头")
	}
	rest = rest[1:]
	if i := strings.IndexAny(rest, "?"); i >= 0 {
		rest = rest[:i]
	}
	dbName = rest

	user, pass := creds, ""
	if i := strings.Index(creds, ":"); i >= 0 {
		user, pass = creds[:i], creds[i+1:]
	}
	// mariadb-dump/客户端要求 --protocol=SOCKET|TCP（不是 unix/tcp），
	// 且 socket 场景应传 --socket= 而不是 --host=（否则会去连默认 TCP 端口）。
	switch network {
	case "unix":
		args = []string{"--protocol=SOCKET", "--socket=" + address, "--user=" + user}
	case "tcp":
		host, port := address, ""
		if i := strings.LastIndex(address, ":"); i >= 0 {
			host, port = address[:i], address[i+1:]
		}
		args = []string{"--protocol=TCP", "--host=" + host, "--user=" + user}
		if port != "" {
			args = append(args, "--port="+port)
		}
	default:
		return nil, "", fmt.Errorf("不支持的连接类型 %q", network)
	}
	if pass != "" {
		args = append(args, "--password="+pass)
	}
	return args, dbName, nil
}

// dumpDatabase 用 mariadb-dump 生成一致性逻辑备份。
func dumpDatabase(dsn, outPath string) error {
	tool, err := findTool(envDumpBin, "mariadb-dump")
	if err != nil {
		return err
	}
	args, dbName, err := dsnToArgs(dsn)
	if err != nil {
		return err
	}
	if dbName == "" {
		return errors.New("DSN 未指定数据库名")
	}
	full := append([]string{"--single-transaction", "--quick", "--skip-lock-tables", "--default-character-set=utf8mb4"}, args...)
	full = append(full, "--databases", dbName)
	cmd := exec.Command(tool, full...)
	cmd.Env = toolEnv(tool)
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdout = f
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mariadb-dump 失败: %w（%s）", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// importSQL 用 mariadb 客户端导入 SQL 文件（恢复）。
func importSQL(dsn, inPath string) error {
	tool, err := findTool(envClient, "mariadb")
	if err != nil {
		return err
	}
	args, dbName, err := dsnToArgs(dsn)
	if err != nil {
		return err
	}
	if dbName != "" {
		args = append(args, "--database="+dbName)
	}
	cmd := exec.Command(tool, args...)
	cmd.Env = toolEnv(tool)
	f, err := os.Open(inPath)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdin = f
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("恢复失败: %w（%s）", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// openDB 打开一个只读用途的连接（诊断/计数）。
func openDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}
