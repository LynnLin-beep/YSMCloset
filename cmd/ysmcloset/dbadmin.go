package main

// MariaDB 运维辅助：DSN 解析、逻辑备份/恢复、只读诊断查询。
//
// 设计依据：docs/adr/0001-storage-mariadb.md（存储从 SQLite 迁到 MariaDB）。
// 为什么用 mariadb-dump 而不是自己遍历表：一致性快照（--single-transaction）与
// 字符集/转义处理属于数据库工具的正确职责，不是本项目的核心逻辑。

import (
	"context"
	"database/sql"

	"errors"
	"fmt"
	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
)

const (
	// defaultDSNFromEnv 的键名；与 scripts/mariadb.sh dsn 输出一致。
	envDBDSN      = "YSMCLOSET_DB_DSN"
	envDumpBin    = "YSMCLOSET_MARIADB_DUMP"
	envClient     = "YSMCLOSET_MARIADB_CLIENT"
	envSQLitePath = "YSMCLOSET_SQLITE_PATH"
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
	if root := os.Getenv("YSMCLOSET_MARIADB_ROOT"); root != "" {
		cand := filepath.Join(root, "usr/bin", name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	// 仓库自带（开发机）优先于 PATH，避免版本错配。
	if exe, err := os.Executable(); err == nil {
		// bin/ysmcloset → 仓库根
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

// storageArgs 归一化存储后端参数：DSN（MariaDB）优先，其次 SQLite 路径。
//
// 两者都没给就报错并给出可操作提示——不做隐式默认，避免误连到意料之外的库。
func storageArgs(dsnFlag, sqliteFlag string) (dsn, sqlitePath string, err error) {
	dsn = strings.TrimSpace(dsnFlag)
	sqlitePath = strings.TrimSpace(sqliteFlag)

	// 显式参数优先于环境变量：用户打了 --sqlite 就不该被 YSMCLOSET_DB_DSN 抢走。
	// 两个显式参数互斥——同时给两个后端属于配置错误，不做"悄悄选一个"。
	if dsn != "" && sqlitePath != "" {
		return "", "", errors.New("不能同时指定 --db-dsn 与 --sqlite（二选一）")
	}
	if dsn != "" || sqlitePath != "" {
		return dsn, sqlitePath, nil
	}
	// 环境变量：MariaDB 优先，其次 SQLite。
	if v := strings.TrimSpace(os.Getenv(envDBDSN)); v != "" {
		return v, "", nil
	}
	if v := strings.TrimSpace(os.Getenv(envSQLitePath)); v != "" {
		return "", v, nil
	}
	return "", "", fmt.Errorf(
		"需要存储后端：--db-dsn / %s（MariaDB）或 --sqlite / %s（SQLite 备选）",
		envDBDSN, envSQLitePath)
}

// ---- SQLite 备选后端的备份/恢复 ----
//
// 两种后端共用同一组命令，但底层机制不同：
//   - MariaDB：mariadb-dump 逻辑备份 / 客户端导入
//   - SQLite ：VACUUM INTO 生成一致性快照 / 文件拷贝（需先清 WAL/SHM）

// backupSQLite 用 VACUUM INTO 生成一致性快照。
func backupSQLite(dbPath, outPath string) error {
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, outPath); err != nil {
		return fmt.Errorf("VACUUM INTO 失败: %w", err)
	}
	return nil
}

// restoreSQLite 用备份文件覆盖数据库文件（先清 WAL/SHM，避免旧日志回放）。
func restoreSQLite(dbPath, inPath string) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return err
	}
	if _, err := os.Stat(dbPath); err == nil {
		prev := dbPath + ".pre-restore." + time.Now().UTC().Format("20060102T150405")
		if err := copyFile(dbPath, prev); err != nil {
			return err
		}
		fmt.Printf("已保存恢复前现场: %s\n", prev)
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	return copyFile(inPath, dbPath)
}

// doctorDB 往 report 里填数据库诊断（两种后端都支持）。
func doctorDB(report map[string]any, dsnFlag, sqliteFlag string) {
	dsn, sqlitePath, err := storageArgs(dsnFlag, sqliteFlag)
	if err != nil {
		report["database"] = "not configured: " + err.Error()
		return
	}
	if dsn != "" {
		report["dbBackend"] = "mariadb"
		doctorMariaDB(report, dsn)
		return
	}
	report["dbBackend"] = "sqlite"
	doctorSQLite(report, sqlitePath)
}

func doctorMariaDB(report map[string]any, dsn string) {
	db, err := openDB(dsn)
	if err != nil {
		report["database"] = "open failed: " + err.Error()
		return
	}
	defer db.Close()
	var ver string
	if err := db.QueryRow("SELECT VERSION()").Scan(&ver); err != nil {
		report["database"] = "query failed: " + err.Error()
		return
	}
	report["database"] = "ok"
	report["dbVersion"] = ver
	for name, q := range map[string]string{
		"migrations":   "SELECT COUNT(*) FROM schema_migrations",
		"models":       "SELECT COUNT(*) FROM models",
		"revisions":    "SELECT COUNT(*) FROM model_revisions",
		"jobs":         "SELECT COUNT(*) FROM jobs",
		"users":        "SELECT COUNT(*) FROM users",
		"bindings":     "SELECT COUNT(*) FROM preview_bindings",
		"policyEpoch":  "SELECT value FROM settings WHERE setting_key='policy_epoch'",
		"catalogEpoch": "SELECT value FROM settings WHERE setting_key='catalog_epoch'",
	} {
		var n int64
		if err := db.QueryRow(q).Scan(&n); err == nil {
			report[name] = n
		} else {
			report[name] = "n/a"
		}
	}
	doctorGroupHeads(report, func() (int64, error) {
		return mariadb.GroupHeadMismatches(context.Background(), db)
	})
}

func doctorSQLite(report map[string]any, path string) {
	if _, err := os.Stat(path); err != nil {
		report["database"] = "not initialized: " + err.Error()
		return
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		report["database"] = "open failed: " + err.Error()
		return
	}
	defer db.Close()
	var ver string
	if err := db.QueryRow("SELECT sqlite_version()").Scan(&ver); err != nil {
		report["database"] = "query failed: " + err.Error()
		return
	}
	report["database"] = "ok"
	report["dbVersion"] = "sqlite " + ver
	for name, q := range map[string]string{
		"migrations":   "SELECT COUNT(*) FROM schema_migrations",
		"models":       "SELECT COUNT(*) FROM models",
		"revisions":    "SELECT COUNT(*) FROM model_revisions",
		"jobs":         "SELECT COUNT(*) FROM jobs",
		"users":        "SELECT COUNT(*) FROM users",
		"bindings":     "SELECT COUNT(*) FROM preview_bindings",
		"policyEpoch":  "SELECT value FROM settings WHERE key='policy_epoch'",
		"catalogEpoch": "SELECT value FROM settings WHERE key='catalog_epoch'",
	} {
		var n int64
		if err := db.QueryRow(q).Scan(&n); err == nil {
			report[name] = n
		} else {
			report[name] = "n/a"
		}
	}
	// 物化组头自检（设计稿 §14.4）。库以只读方式打开（mode=ro），这条查询只读。
	doctorGroupHeads(report, func() (int64, error) {
		return sqlite.GroupHeadMismatches(context.Background(), db)
	})
}

// doctorGroupHeads 往 report 里填「物化组头与现算不一致」的自检结果（设计稿 §14.4）。
//
// 口径（写进输出，避免被误读）：**全量精确**，按行计——把窗口函数现算出的
// (代表身份, 组内版本数) 与 models.is_group_head / group_version_count 逐行比较，
// 任一项不等计 1 行。50k 行一次全扫（几十毫秒级），doctor 是离线自检，不在请求路径上。
//
// 为什么不分批/抽样：这两列的失效方式是"某条写路径漏了重算"，症状集中在少数刚被
// 改过的组；抽样会正好漏掉它们，而全量的代价可以忽略。
//
// 0 = 一致；>0 = 有写路径漏维护（或有人绕过仓储直接改库）——修法见 runbook：
// 先定位漏维护的路径，再手工执行 0005/0007 迁移里的回填 SQL（那条 SQL 是幂等的）。
func doctorGroupHeads(report map[string]any, count func() (int64, error)) {
	n, err := count()
	if err != nil {
		// 老库没跑过 0005/0007（列不存在）时这里是 n/a，而不是让 doctor 失败：
		// doctor 的价值在于"库连不上也能报出原因"，自检项不能把它拖垮。
		report["groupHeadMismatch"] = "n/a: " + err.Error()
		return
	}
	report["groupHeadMismatch"] = fmt.Sprintf("%d 行（口径：全量精确，按行比较 is_group_head 与 group_version_count；0 表示与现算收敛一致）", n)
}

// trimSpace 是 strings.TrimSpace 的本地别名，减少调用点噪声。
func trimSpace(s string) string { return strings.TrimSpace(s) }
