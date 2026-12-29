package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/mcpserver"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
)

// runMCP 启动标准 MCP (JSON-RPC 2.0 over stdio) 服务，供外部 AI 客户端分类与整理模型。
//
// 所有日志均写到 stderr，保证 stdout 仅输出纯净 JSON-RPC 帧；
// 必须绑定库内真实启用中的 editor/admin 账户，严格走现有 ACL 与审计。
func runMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录")
	as := fs.String("as", "", "以哪个编辑者/管理员身份执行（默认第一个启用中的 admin）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir, Logger: logger})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p, err := resolveEditorOrAdminPrincipal(ctx, rt.DB, *as)
	if err != nil {
		return err
	}
	logger.Info("ysmcloset mcp server started (stdio)", "user", p.Username, "role", p.Role, "aiEnabled", rt.Classifier != nil)

	srv := &mcpserver.Server{
		App:        rt.App,
		Classifier: rt.Classifier,
		Principal:  p,
		Version:    version,
	}
	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// runClassify 调用内置 OpenAI 兼容 AI 接口分类单个或批量模型。
//
// 默认预演（只打印建议不写库）；加 --apply 直接落库，加 --enqueue 写入持久队列由 ysmcloset serve 后台异步执行。
func runClassify(args []string) error {
	fs := flag.NewFlagSet("classify", flag.ExitOnError)
	dbDSN := fs.String("db-dsn", "", "MariaDB 连接串（默认取 YSMCLOSET_DB_DSN）")
	sqliteFlag := fs.String("sqlite", "", "SQLite 备选后端数据库文件（未设 --db-dsn 时生效）")
	dataDir := fs.String("data-dir", envOr("YSMCLOSET_DATA_DIR", ".data"), "数据目录")
	as := fs.String("as", "", "以哪个编辑者/管理员身份执行（默认第一个启用中的 admin）")
	modelID := fs.String("model", "", "只分类指定模型 ID（留空则按列表批量处理）")
	query := fs.String("q", "", "批量筛选关键字")
	untagged := fs.Bool("untagged", true, "批量模式仅处理缺少非分级分类标签的模型")
	limit := fs.Int("limit", 20, "批量模式最多处理的模型数（1-100）")
	apply := fs.Bool("apply", false, "实际写入标签（默认仅预演输出建议）")
	allowCreate := fs.Bool("allow-create-tags", false, "允许管理员自动创建 AI 建议的新标签（严禁创建 rating）")
	minConf := fs.Float64("min-confidence", 0, "自动落库的最低置信度（0-1，默认取 YSMCLOSET_AI_MIN_CONFIDENCE 或 0.75）")
	vision := fs.Bool("vision", false, "启用多模态预览贴图视觉分类（显式指定时覆盖 YSMCLOSET_AI_VISION）")
	enqueue := fs.Bool("enqueue", false, "不直接调用 AI，改为入队持久作业交给 ysmcloset serve 异步消费")
	asJSON := fs.Bool("json", false, "以 JSON 输出结果")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var useVision *bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "vision" {
			v := *vision
			useVision = &v
		}
	})

	dsn, sqlitePath, err := storageArgs(*dbDSN, *sqliteFlag)
	if err != nil {
		return err
	}
	rt, err := wire.Build(wire.Options{DSN: dsn, SQLitePath: sqlitePath, DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer rt.DB.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, err := resolveEditorOrAdminPrincipal(ctx, rt.DB, *as)
	if err != nil {
		return err
	}

	aiCfg := wire.AIConfig()
	effectiveApply := *apply || aiCfg.AutoApply
	effectiveAllowCreate := *allowCreate || aiCfg.AllowCreateTags
	effectiveMinConf := *minConf
	if effectiveMinConf <= 0 {
		effectiveMinConf = aiCfg.MinConfidence
	}

	if *enqueue && !effectiveApply {
		return errors.New("--enqueue 模式需要显式开启 --apply 或设置 YSMCLOSET_AI_AUTO_APPLY=true（避免后台作业消耗 token 后空跑丢弃结果）")
	}

	var targets []domain.ModelID
	if id := strings.TrimSpace(*modelID); id != "" {
		targets = []domain.ModelID{domain.ModelID(id)}
	} else {
		n := *limit
		if n <= 0 || n > 100 {
			n = 20
		}
		targets, err = collectClassifyTargets(ctx, rt.App, p, *query, *untagged, n)
		if err != nil {
			return err
		}
	}

	if *enqueue {
		enqueued := make([]map[string]any, 0, len(targets))
		for _, id := range targets {
			payloadBytes, err := json.Marshal(wire.ClassifyJobPayload{
				ModelID:         id,
				ActorUserID:     p.UserID,
				Apply:           effectiveApply,
				AllowCreateTags: effectiveAllowCreate,
				MinConfidence:   effectiveMinConf,
				UseVision:       useVision,
			})
			if err != nil {
				return err
			}
			jobID, created, err := rt.Queue.Enqueue(ctx, domain.Job{
				Kind:      domain.JobClassifyModel,
				DedupeKey: "classify|" + string(id),
				Payload:   string(payloadBytes),
			})
			if err != nil {
				return err
			}
			enqueued = append(enqueued, map[string]any{
				"modelId": id,
				"jobId":   jobID,
				"created": created,
			})
		}
		if *asJSON {
			out, _ := json.MarshalIndent(enqueued, "", "  ")
			fmt.Println(string(out))
			return nil
		}
		for _, item := range enqueued {
			fmt.Printf("enqueued model=%s job=%s created=%v\n", item["modelId"], item["jobId"], item["created"])
		}
		return nil
	}

	if rt.Classifier == nil {
		return errors.New("未配置 AI 分类器：请设置环境变量 YSMCLOSET_AI_BASE_URL 与 YSMCLOSET_AI_MODEL（如本地 Ollama 或 OpenAI 兼容接口）")
	}

	results := make([]*classifier.Result, 0, len(targets))
	for _, id := range targets {
		res, err := rt.Classifier.ClassifyModel(ctx, p, id, classifier.Options{
			Apply:           effectiveApply,
			AllowCreateTags: effectiveAllowCreate,
			MinConfidence:   effectiveMinConf,
			UseVision:       useVision,
		})
		if err != nil {
			return fmt.Errorf("classify %s: %w", id, err)
		}
		results = append(results, res)
	}
	if *asJSON {
		out, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	for _, res := range results {
		status := "dry-run"
		if res.Applied {
			status = fmt.Sprintf("applied(%d)", len(res.AppliedTags))
		} else if res.SkippedReason != "" {
			status = "skipped:" + res.SkippedReason
		}
		if res.UsedVision {
			status += ",vision"
		}
		fmt.Printf("%-14s %-32s conf=%.2f matched=%d new=%d [%s]\n",
			res.ModelID, res.DisplayName, res.Confidence, len(res.MatchedTags), len(res.SuggestedNewTags), status)
	}
	return nil
}

// collectClassifyTargets 沿游标分页收集待分类模型 ID，避免 --untagged 在首页全已打标时提前返回空结果。
func collectClassifyTargets(ctx context.Context, svc app.Service, p domain.Principal, query string, untagged bool, limit int) ([]domain.ModelID, error) {
	const maxPages = 50
	targets := make([]domain.ModelID, 0, limit)
	cursor := ""
	pageSize := limit
	if untagged && pageSize < 50 {
		pageSize = 50
	}
	if pageSize > 100 {
		pageSize = 100
	}
	for pageNum := 0; pageNum < maxPages && len(targets) < limit; pageNum++ {
		page, err := svc.Search(ctx, p, app.SearchRequest{
			Query:  query,
			Cursor: cursor,
			Limit:  pageSize,
		})
		if err != nil {
			return nil, err
		}
		for _, m := range page.Items {
			if untagged && modelHasNonRatingTag(m.Tags) {
				continue
			}
			targets = append(targets, m.ID)
			if len(targets) >= limit {
				break
			}
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	return targets, nil
}

func modelHasNonRatingTag(tags []domain.Tag) bool {
	for _, t := range tags {
		if t.Type != domain.TagRating {
			return true
		}
	}
	return false
}

// resolveEditorOrAdminPrincipal 解析 MCP/AI 分类使用的真实主体（支持指定 editor 或 admin；留空取首个启用 admin）。
func resolveEditorOrAdminPrincipal(ctx context.Context, db app.Store, as string) (domain.Principal, error) {
	if strings.TrimSpace(as) == "" {
		return resolveCLIPrincipal(ctx, db, "")
	}
	var p domain.Principal
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		u, err := tx.Identities().UserByUsername(ctx, strings.TrimSpace(as))
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return fmt.Errorf("未找到用户 %q", as)
			}
			return err
		}
		if !u.Active {
			return fmt.Errorf("用户 %q 已禁用", u.Username)
		}
		if u.Role != domain.RoleEditor && u.Role != domain.RoleAdmin {
			return fmt.Errorf("用户 %q 角色为 %s，至少需要 editor 权限", u.Username, u.Role)
		}
		groups, err := tx.Identities().GroupsOfUser(ctx, u.ID)
		if err != nil {
			return err
		}
		pe, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		p = domain.Principal{
			UserID:      u.ID,
			Username:    u.Username,
			Role:        u.Role,
			Active:      u.Active,
			Groups:      groups,
			PolicyEpoch: pe,
		}
		return nil
	})
	return p, err
}
