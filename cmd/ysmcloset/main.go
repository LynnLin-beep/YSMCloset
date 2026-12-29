// Command ysmcloset 是 YSMCloset 的服务入口。
//
// 子命令：
//
//	serve      启动 Web 服务（同源 API + 前端）
//	scan       对某个根目录立即执行一次对账（不入队）
//	doctor     打印工具链、数据库、沙箱与迁移状态
//	backup     用 mariadb-dump 做一致性逻辑备份（MariaDB）
//	restore    从备份恢复（默认先备份现场；恢复后需重新对账源目录）
//	user-init  创建初始管理员并打印一次性口令
//	backfill-groups  回填历史模型的版本组归属（幂等，可重复执行）
//	groups     手工查看与整理模型版本组（list/merge/split/rename）
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
	"github.com/LynnLin-beep/YSMCloset/internal/identity"
	"github.com/LynnLin-beep/YSMCloset/internal/jobs"
	"github.com/LynnLin-beep/YSMCloset/internal/platform"
	"github.com/LynnLin-beep/YSMCloset/internal/scanner"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
)

// version 由构建注入（-ldflags "-X main.version=..."）；未注入时为 dev。
var version = "dev"

func main() {
	// 隔离自检子进程分支：必须最先执行（见 internal/platform/isolation_linux.go）。
	platform.MaybeRunIsolationProbe()
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "scan":
		err = runScan(args)
	case "doctor":
		err = runDoctor(args)
	case "backup":
		err = runBackup(args)
	case "restore":
		err = runRestore(args)
	case "user-init":
		err = runUserInit(args)
	case "migrate-from-sqlite":
		err = runMigrateFromSQLite(args)
	case "tags-sync":
		err = runTagsSync(args)
	case "migrate-to-sqlite":
		err = runMigrateToSQLite(args)
	case "backfill-groups":
		err = runBackfillGroups(args)
	case "groups":
		err = runGroups(args)
	case "mcp":
		err = runMCP(args)
	case "classify":
		err = runClassify(args)
	case "-h", "--help", "help":
		usage()
		return
	case "version":
		fmt.Println(version)
		return
	default:
		fmt.Fprintf(os.Stderr, "未知子命令 %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ysmcloset %s: %v\n", cmd, err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `用法: ysmcloset <serve|scan|doctor|backup|restore|user-init|migrate-from-sqlite|migrate-to-sqlite|tags-sync|backfill-groups|groups> [flags]

  serve      启动 Web 服务（默认只监听 127.0.0.1）
  scan       对根目录执行一次对账
  doctor     打印环境与数据库诊断
  backup     备份数据库（一致性快照）
  restore    从备份恢复
  user-init  创建初始管理员（打印一次性口令）
  migrate-from-sqlite  SQLite → MariaDB（支持 --checkpoint 续跑、--since 追加审计）
  migrate-to-sqlite    MariaDB → SQLite（回滚路径）
  tags-sync            文件名 ↔ 自定义标签同步（默认预演，--apply 才改文件）
  backfill-groups      回填历史模型的版本组归属（幂等，可重复执行）
  groups               模型版本组：list 看版本、merge/split 人工拆并、rename 改标题
  mcp                  启动标准 MCP (stdio) 服务，供外部 AI 客户端分类与整理模型
  classify             调用内置 OpenAI 兼容 AI 接口自动分类模型（默认预演，--apply 才写库，--enqueue 入队异步执行）

`)
}

// ---- serve ----

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	addr := fs.String("addr", "127.0.0.1:8080", "监听地址（默认仅 loopback）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录（不得位于 SMB/NFS）")
	webDir := fs.String("web-dir", "web/dist", "前端静态目录（不存在时只提供 API）")
	openBrowser := fs.Bool("open", false, "启动后打开系统浏览器（仅桌面便利功能）")
	secureCookie := fs.Bool("secure-cookie", false, "会话 Cookie 加 Secure（生产 HTTPS 必须开启）")
	allowedOrigins := fs.String("allowed-origins", "", "额外信任的写请求 Origin，逗号分隔")
	enableLoop := fs.Bool("jobs", true, "在后台消费持久队列")
	_ = openBrowser // 故意不自动拉起浏览器：无头环境常见，且打开浏览器属可选便利功能。
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger.Info("starting ysmcloset", "version", version, "dataDir", *dataDir, "addr", *addr)

	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir, Logger: logger, EnableJobLoop: *enableLoop})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	sb := platform.Probe()
	logger.Info("sandbox probe", "detail", sb.String())
	if allowed, reason := platform.DecodeAllowed(sb); !allowed {
		logger.Warn("untrusted decode disabled (index-only)", "reason", reason)
	}

	// 检索缓存生效配置打一行（设计稿 §10.6 / §11.5 的可观测项）：命中率不可见，配置也常被
	// 环境变量悄悄改掉（例如运维为排障设了 YSMCLOSET_CACHE_DISABLED=1 却忘了摘）。
	// 与 doctor 同源（wire.CacheConfig），两处不会各说一套。
	{
		cc := wire.CacheConfig()
		logger.Info("search cache",
			"enabled", cc.CacheEnabled(),
			"ttl", cc.CacheTTL.String(),
			"entries", cc.CacheSize,
			"maxBytes", cc.CacheMaxBytes,
			"idSnapshots", cc.IdSnapshotSize,
			"idSnapshotBytes", cc.IdSnapshotMaxBytes,
			// SWR（设计稿 §12）：过期请求先返回旧快照、重建挪到后台。开关与陈旧上限
			// 都打在启动行里——"为什么这段时间数字偏旧"与"为什么 TTL 尖峰还在"
			// 这两类问题，第一个该看的就是这两个值。
			"swr", cc.SWREnabled(),
			"staleMaxFactor", cc.StaleMaxFactor)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var bgWG sync.WaitGroup
	if *enableLoop {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			logger.Info("job loop started")
			if err := rt.RunJobLoop(ctx, "ysmcloset-serve"); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("job loop stopped", "err", err)
			}
		}()
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		sessionJanitor(ctx, rt.DB, logger)
	}()

	// 登录限速两层（见 httpapi.Config 的注释）：第一层按「用户名 + 远端」，
	// 第二层只按远端。0 = 未配置，交给 httpapi 的默认值。
	api := httpapi.New(rt.App, httpapi.Config{
		CookieSecure:         *secureCookie,
		AllowedOrigins:       splitCSV(*allowedOrigins),
		LoginRatePerSecond:   envFloat("YSMCLOSET_LOGIN_RATE"),
		LoginBurst:           envCount("YSMCLOSET_LOGIN_BURST"),
		LoginIPRatePerSecond: envFloat("YSMCLOSET_LOGIN_IP_RATE"),
		LoginIPBurst:         envCount("YSMCLOSET_LOGIN_IP_BURST"),
		Logf: func(format string, args ...any) {
			logger.Error(fmt.Sprintf(format, args...))
		},
		Classifier: rt.Classifier,
	})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", api)
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/readyz", readyzHandler(rt.DB))
	// 注意：`GET /` 与 `/api/v1/` 在 Go 1.22 的 mux 里会 panic
	// （前者方法更具体、路径更泛）。降级分支因此用不带方法的 `/` 注册，
	// 并在处理器里自行判定路径与方法——「前端未构建」必须能降级，而不是启动即崩。
	if fi, err := os.Stat(*webDir); err == nil && fi.IsDir() {
		mux.Handle("/", spaHandler(*webDir))
		logger.Info("serving web assets", "dir", *webDir)
	} else {
		logger.Warn("web assets not found; serving API only",
			"webDir", *webDir, "hint", "pnpm -C web build")
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "private, no-store")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"service": "ysmcloset",
				"version": version,
				"hint":    "API 在 /api/v1；前端未构建（pnpm -C web build）",
			})
		})
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", *addr)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		logger.Info("shutting down")
		shutdownErr := srv.Shutdown(shutdownCtx)
		// 等待后台作业循环与会话清理协程退出后再关闭数据库连接池，避免在途事务被中途掐断。
		waitBackground(shutdownCtx, &bgWG, logger)
		return shutdownErr
	case err := <-errCh:
		stop()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		waitBackground(waitCtx, &bgWG, logger)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func waitBackground(ctx context.Context, wg *sync.WaitGroup, logger *slog.Logger) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		logger.Warn("background goroutines did not exit before shutdown timeout")
	}
}

// healthz 只返回最小存活状态，不暴露库存量或版本细节之外的内部信息。
func healthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version})
}

// readyzHandler 检查数据库连通性（就绪探针）；连不上时返回 503。
func readyzHandler(pinger interface{ Ping(context.Context) error }) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if pinger == nil || pinger.Ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "unavailable", "version": version})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version})
	}
}

// spaHandler 提供前端静态文件，未知路径回落到 index.html（客户端路由）。
//
// 所有静态响应统一补齐安全响应头，HTML 入口强制下发严格 CSP 并禁止缓存，
// 带内容哈希的 /assets/* 产物启用长期不可变缓存。
func spaHandler(dir string) http.Handler {
	absDir, _ := filepath.Abs(dir)
	fs := http.FileServer(http.Dir(dir))
	applySecurityHeaders := func(w http.ResponseWriter, isHTML bool, isHashedAsset bool) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if isHTML {
			h.Set("Content-Security-Policy", httpapi.DefaultCSP)
			h.Set("Cache-Control", "no-cache, no-store, must-revalidate")
			h.Set("Pragma", "no-cache")
		} else if isHashedAsset {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := filepath.Clean(r.URL.Path)
		if clean == "/" || clean == "." {
			applySecurityHeaders(w, true, false)
			fs.ServeHTTP(w, r)
			return
		}
		rel := filepath.FromSlash(strings.TrimPrefix(clean, "/"))
		target := filepath.Join(dir, rel)
		if absDir != "" {
			if absTarget, err := filepath.Abs(target); err == nil {
				if rpath, err := filepath.Rel(absDir, absTarget); err != nil || strings.HasPrefix(rpath, "..") {
					http.NotFound(w, r)
					return
				}
			}
		}
		if st, err := os.Stat(target); err == nil && !st.IsDir() {
			ext := strings.ToLower(filepath.Ext(target))
			isHTML := ext == ".html" || ext == ".htm"
			isHashed := strings.HasPrefix(clean, "/assets/") && !isHTML
			applySecurityHeaders(w, isHTML, isHashed)
			fs.ServeHTTP(w, r)
			return
		}
		applySecurityHeaders(w, true, false)
		http.ServeFile(w, r, filepath.Join(dir, "index.html"))
	})
}

// sessionJanitor 周期清理过期会话（设计稿 §4.2：会话存期限，过期即失效）。
func sessionJanitor(ctx context.Context, db app.Store, log *slog.Logger) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				n, err := tx.Sessions().DeleteExpired(ctx, time.Now().UTC())
				if err != nil {
					return err
				}
				if n > 0 {
					log.Info("expired sessions removed", "count", n)
				}
				return nil
			})
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Warn("session janitor failed", "err", err)
			}
		}
	}
}

// ---- scan ----

func runScan(args []string) error {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录")
	rootPath := fs.String("root", "", "要扫描的根目录绝对路径（须已在数据库中登记）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rootPath == "" {
		return errors.New("--root 必填")
	}
	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	rootID, err := findRootByPath(rt.DB, *rootPath)
	if err != nil {
		return err
	}
	report, err := rt.Scanner.Reconcile(context.Background(), rootID, scanner.ModeFull)
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(report, "", "  ")
	fmt.Println(string(out))
	return nil
}

func findRootByPath(db app.Store, path string) (domain.RootID, error) {
	var id domain.RootID
	err := db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		roots, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		for _, r := range roots {
			if r.Path == path {
				id = r.ID
				return nil
			}
		}
		return fmt.Errorf("根目录未登记: %s", path)
	})
	return id, err
}

// ---- doctor ----

func runDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录")
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sb := platform.Probe()
	decodeAllowed, decodeReason := platform.DecodeAllowed(sb)
	report := map[string]any{
		"version":         version,
		"goVersion":       goVersion(),
		"sandbox":         sb.String(),
		"decodeAllowed":   decodeAllowed,
		"decodeReason":    decodeReason,
		"dataDir":         *dataDir,
		"cacheRoot":       wire.CacheRoot(*dataDir),
		"tlsVerified":     false,
		"windowsVerified": false, // 平台口径：本环境只能验收 Linux
	}
	// 检索缓存（设计稿 §10 分面/总数 + §11 代表 id 快照 + §12 SWR）：doctor 报的是
	// **生效配置**，不是运行期计数——缓存计数只存在于活着的进程里，而 doctor 不该为了
	// 几个数字把整个 Runtime 组起来（库连不上时 doctor 仍要能跑）。命中率与 SWR 计数
	// 看 serve 启动行的同源配置 + App.CacheStats()/SnapshotStats()/CacheSWRStats()。
	cacheCfg := wire.CacheConfig()
	report["searchCache"] = fmt.Sprintf("enabled=%t ttl=%s entries=%d maxBytes=%d idSnapshots=%d idSnapshotBytes=%d swr=%t staleMaxFactor=%d",
		cacheCfg.CacheEnabled(), cacheCfg.CacheTTL, cacheCfg.CacheSize, cacheCfg.CacheMaxBytes,
		cacheCfg.IdSnapshotSize, cacheCfg.IdSnapshotMaxBytes,
		cacheCfg.SWREnabled(), cacheCfg.StaleMaxFactor)

	// 物化组头（设计稿 §14.2/§14.4）：报**生效开关**；"头与现算不一致"的行数由 doctorDB
	// 在连上库之后补（groupHeadMismatch），因为那需要真的跑一次全量自检。
	ratio := wire.GroupHeadRatio()
	if ratio <= 0 {
		ratio = app.DefaultGroupHeadRatio
	}
	report["groupHead"] = fmt.Sprintf(
		"materialized=%t correctionRatio=%d%% (YSMCLOSET_GROUP_HEAD=0 退回现算；YSMCLOSET_GROUP_HEAD_RATIO 调需要补正的组占比阈值)",
		wire.GroupHeadEnabled(), ratio)

	// 单作业上限（资源保护）：0 表示不设上限。doctor 展示它，运维排"作业一直 running"
	// 时才知道自己被什么限制住了。
	if timeout := wire.JobTimeout(); timeout > 0 {
		report["jobTimeout"] = fmt.Sprintf("%s (YSMCLOSET_JOB_TIMEOUT；超时按 quota 失败、不自动重排)", timeout)
	} else {
		report["jobTimeout"] = "off (YSMCLOSET_JOB_TIMEOUT=0：单作业无上限)"
	}

	if aiCfg := wire.AIConfig(); aiCfg.Enabled() {
		report["aiClassifier"] = fmt.Sprintf("enabled model=%s minConfidence=%.2f vision=%t autoApply=%t allowCreateTags=%t (YSMCLOSET_AI_BASE_URL/YSMCLOSET_AI_MODEL)",
			aiCfg.Model, aiCfg.MinConfidence, aiCfg.Vision, aiCfg.AutoApply, aiCfg.AllowCreateTags)
	} else {
		report["aiClassifier"] = "disabled (未配置 YSMCLOSET_AI_BASE_URL / YSMCLOSET_AI_MODEL)"
	}

	// 数据库诊断：连不上不算 doctor 失败，但要把原因原样报出来。
	doctorDB(report, *dbDSN, *sqliteFlag)
	if *asJSON {
		out, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	for _, k := range sortedKeys(report) {
		fmt.Printf("%-16s %v\n", k+":", report[k])
	}
	return nil
}

// ---- backup / restore ----

// ---- user-init ----

func runUserInit(args []string) error {
	fs := flag.NewFlagSet("user-init", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录")
	username := fs.String("username", "admin", "管理员用户名")
	role := fs.String("role", string(domain.RoleAdmin), "角色（admin/editor/viewer）")
	password := fs.String("password", "", "指定口令（留空则生成一次性口令）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	pw := *password
	generated := false
	if pw == "" {
		pw, err = randomPassword()
		if err != nil {
			return err
		}
		generated = true
	}
	r := domain.Role(*role)
	if !r.Valid() {
		return fmt.Errorf("未知角色 %q", *role)
	}
	hasher := identity.NewHasher()
	hash, err := hasher.Hash(pw)
	if err != nil {
		return err
	}
	now := domain.Time(time.Now())
	u := domain.User{
		ID:           domain.UserID(app.RandomIDGen{}.NewID(app.PrefixUser)),
		Username:     *username,
		PasswordHash: hash,
		Role:         r,
		Active:       true,
		RowVersion:   1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if err := rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		return tx.Identities().CreateUser(ctx, u)
	}); err != nil {
		return err
	}
	fmt.Printf("已创建账户 %s（角色 %s）\n", u.Username, u.Role)
	if generated {
		fmt.Println("一次性口令（只显示这一次，请立即保存）：")
		fmt.Println("  " + pw)
	}
	return nil
}

func randomPassword() (string, error) {
	var b [18]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ---- helpers ----

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envCount 读非负整数环境变量；未设置/非法/负数一律返回 0（交给调用方回落默认值）。
//
// 与 internal/wire 的 envCount 同一裁决：**不**把"写错了"当成"用 0"以外的语义，
// 0 在所有使用处都表示"没配，用默认值"。
func envCount(key string) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// envFloat 读非负浮点环境变量；未设置/非法/负数一律返回 0。
func envFloat(key string) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0
	}
	return f
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// goVersion 返回运行时 Go 版本（doctor 用）。
func goVersion() string { return runtime.Version() }

// sortedKeys 返回稳定排序的 map 键，保证 doctor 输出可 diff。
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// 说明：jobs 包类型仅出现在 Runtime.Queue 字段上，这里不直接引用。
var _ = jobs.DefaultLease

// ---- backup / restore（MariaDB）----

func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	out := fs.String("out", "", "备份输出文件路径（.sql）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out 必填")
	}
	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
		return err
	}
	// mariadb-dump --single-transaction：不锁表的一致性逻辑备份（InnoDB）。
	var backupErr error
	if dsn != "" {
		backupErr = dumpDatabase(dsn, *out)
	} else {
		backupErr = backupSQLite(sqlitePath, *out)
	}
	if backupErr != nil {
		return fmt.Errorf("备份失败: %w", err)
	}
	fi, err := os.Stat(*out)
	if err != nil {
		return err
	}
	fmt.Printf("已备份到 %s (%d 字节)\n", *out, fi.Size())
	fmt.Println("提醒：备份不含预览缓存与源模型资产（前者可重建，后者请另行备份）")
	return nil
}

func runRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	in := fs.String("in", "", "备份文件路径（.sql）")
	skipBackup := fs.Bool("skip-pre-backup", false, "恢复前不做现场备份（默认会先 dump 一份）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("--in 必填")
	}
	if _, err := os.Stat(*in); err != nil {
		return err
	}
	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	// 恢复前先备份现场：数据库恢复不可逆，这一步不能省。
	if !*skipBackup {
		prev := strings.TrimSuffix(*in, filepath.Ext(*in)) + ".pre-restore." + time.Now().UTC().Format("20060102T150405") + ".sql"
		var prevErr error
		if dsn != "" {
			prevErr = dumpDatabase(dsn, prev)
		} else {
			prevErr = backupSQLite(sqlitePath, prev)
		}
		if prevErr != nil {
			return fmt.Errorf("恢复前备份失败（可用 --skip-pre-backup 跳过）: %w", err)
		}
		fmt.Printf("已保存恢复前现场: %s\n", prev)
	}
	if dsn != "" {
		if err := importSQL(dsn, *in); err != nil {
			return err
		}
	} else {
		if err := restoreSQLite(sqlitePath, *in); err != nil {
			return err
		}
	}
	fmt.Printf("已从 %s 恢复\n", *in)
	fmt.Println("后续要求：重新对账源目录、失效旧会话、重新校验授权绑定（见 docs/operations/runbook.md）")
	return nil
}
