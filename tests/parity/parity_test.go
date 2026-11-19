// Package parity 用**同一批数据、同一组操作**分别跑 SQLite 与 MariaDB 适配器，
// 断言两者行为等价。
//
// 存在意义：存储后端从 SQLite 迁到 MariaDB（docs/adr/0001-storage-mariadb.md），
// 「看起来合理」不足以证明没有语义漂移——检索范围、分面计数、去重、租约、412 语义
// 都必须逐条对齐。本测试是这次迁移的主要证据。
package parity

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
	"github.com/ysm-model-manager/ymm/internal/persistence/sqlite"
	"github.com/ysm-model-manager/ymm/internal/search"
)

// backend 是一个已打开、已迁移、空的存储实现。
type backend struct {
	name  string
	store app.Store
}

// openBackends 返回可用的后端列表；MariaDB 不可用时**失败**而不是跳过，
// 否则「等价性」在最需要它的机器上会静默消失。
func openBackends(t *testing.T) []backend {
	t.Helper()
	out := []backend{{name: "sqlite", store: openSQLite(t)}}
	out = append(out, backend{name: "mariadb", store: openMariaDB(t)})
	return out
}

func openSQLite(t *testing.T) app.Store {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "parity.db"))
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openMariaDB(t *testing.T) app.Store {
	t.Helper()
	admin := os.Getenv("YMM_DB_ADMIN_DSN")
	base := os.Getenv("YMM_DB_DSN")
	if admin == "" || base == "" {
		t.Fatalf("需要 MariaDB：先跑 scripts/mariadb.sh start && scripts/mariadb.sh initdb，并设置 YMM_DB_DSN / YMM_DB_ADMIN_DSN")
	}
	name := fmt.Sprintf("ymm_parity_%d", rand.Int63())
	adminDB, err := sql.Open("mysql", admin)
	if err != nil {
		t.Fatalf("admin open: %v", err)
	}
	defer adminDB.Close()
	if _, err := adminDB.Exec("CREATE DATABASE `" + name + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		t.Fatalf("create parity db: %v", err)
	}
	// 普通用户默认没有新库权限：必须显式授权（unix socket 下服务端看到的 host 是 localhost）。
	user := mysqlUser(t, base)
	if _, err := adminDB.Exec("GRANT ALL PRIVILEGES ON `" + name + "`.* TO `" + user + "`@'localhost'"); err != nil {
		t.Fatalf("grant parity db to %s: %v", user, err)
	}
	dsn := replaceDBName(base, name)
	db, err := mariadb.Open(dsn)
	if err != nil {
		t.Fatalf("mariadb open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		cleanupDB, cerr := sql.Open("mysql", admin)
		if cerr == nil {
			_, _ = cleanupDB.Exec("DROP DATABASE IF EXISTS `" + name + "`")
			_ = cleanupDB.Close()
		}
	})
	return db
}

// replaceDBName 把 DSN 里的库名替换成 name。
func replaceDBName(dsn, name string) string {
	// 形如 user:pass@unix(/sock)/dbname?params 或 .../dbname
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 {
		return dsn
	}
	head := dsn[:slash+1]
	rest := dsn[slash+1:]
	if i := strings.Index(rest, "?"); i >= 0 {
		return head + name + rest[i:]
	}
	return head + name
}

// snapshot 是可比较的行为快照。
type snapshot struct {
	// Search 结果按「查询名 -> 命中模型 ID 列表」
	Search map[string][]string `json:"search"`
	// Facets 按「查询名 -> 分面类型 -> 标签ID -> 计数」
	Facets map[string]map[string]map[string]int `json:"facets"`
	// Suggest 结果按「前缀 -> 标签名列表」
	Suggest map[string][]string `json:"suggest"`
	// Pending 是按创建时间排序的待审条目 ID
	Pending []string `json:"pending"`
	// CountVisibleWithTag 按标签名 -> 计数
	CountVisibleWithTag map[string]int `json:"countVisibleWithTag"`
	// Conflicts 记录并发控制结果（是否返回 412）
	Conflicts map[string]bool `json:"conflicts"`
	// Jobs 记录队列行为
	Jobs map[string]string `json:"jobs"`
	// Audit 记录审计顺序（action:objectId）
	Audit []string `json:"audit"`
}

// seed 写入一批固定数据，返回可复用的标识。
type seeded struct {
	groups    map[string]domain.GroupID
	tags      map[string]domain.TagID
	models    map[string]domain.ModelID
	revisions map[string]domain.RevisionID
	sources   map[string]domain.SourceID
}

// seedAll 用**固定时间戳**写入数据，保证两个后端完全可比。
func seedAll(t *testing.T, store app.Store) seeded {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	s := seeded{
		groups:    map[string]domain.GroupID{"a": "grp_a", "b": "grp_b"},
		tags:      map[string]domain.TagID{},
		models:    map[string]domain.ModelID{},
		revisions: map[string]domain.RevisionID{},
		sources:   map[string]domain.SourceID{},
	}
	err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		for _, g := range []string{"a", "b"} {
			if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: s.groups[g], Name: "group-" + g, CreatedAt: base}); err != nil {
				return err
			}
		}
		// 标签：author / work / rating(受限 → 组 a) / custom(受限 → 组 a+b)
		tags := []domain.Tag{
			{ID: "tag_author_miku", Type: domain.TagAuthor, Name: "Miku", Canonical: "miku"},
			{ID: "tag_author_luka", Type: domain.TagAuthor, Name: "Luka", Canonical: "luka"},
			{ID: "tag_work_vocaloid", Type: domain.TagWork, Name: "Vocaloid", Canonical: "vocaloid"},
			{ID: "tag_char_miku", Type: domain.TagCharacter, Name: "初音未来", Canonical: "初音未来"},
			{ID: "tag_rating_all", Type: domain.TagRating, Name: "all-ages", Canonical: "all-ages"},
			{ID: "tag_custom_restricted", Type: domain.TagCustom, Name: "restricted", Canonical: "restricted"},
		}
		for _, tg := range tags {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		// 两个受限标签策略：rating→a，custom→a+b
		if err := tx.Policies().Set(ctx, "tag_rating_all", []domain.GroupID{s.groups["a"]}, base); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, "tag_custom_restricted", []domain.GroupID{s.groups["a"], s.groups["b"]}, base); err != nil {
			return err
		}
		// 根与来源
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root_1", Path: "/fixtures", Label: "f", Enabled: true, CreatedAt: base}); err != nil {
			return err
		}
		type modelSeed struct {
			key    string
			name   string
			tags   []domain.TagID
			state  domain.ModelState
			sec    int
			srcRel string
		}
		seeds := []modelSeed{
			{"miku", "Miku Original", []domain.TagID{"tag_author_miku", "tag_work_vocaloid", "tag_char_miku"}, domain.ModelPublished, 1, "miku"},
			{"luka", "Luka 002", []domain.TagID{"tag_author_luka", "tag_work_vocaloid"}, domain.ModelPublished, 2, "luka"},
			{"fox", "Kitsune Fox", []domain.TagID{"tag_author_miku"}, domain.ModelPublished, 3, "fox"},
			{"初音", "初音未来 二号", []domain.TagID{"tag_char_miku"}, domain.ModelPublished, 4, "hatsune"},
			{"pending", "Pending Model", nil, domain.ModelPendingReview, 5, "pending"},
		}
		for _, ms := range seeds {
			srcID := domain.SourceID("src_" + ms.key)
			modelID := domain.ModelID("mdl_" + ms.key)
			revID := domain.RevisionID("rev_" + ms.key)
			s.sources[ms.key] = srcID
			s.models[ms.key] = modelID
			if _, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: srcID, RootID: "root_1", RelPath: ms.srcRel, FileKind: domain.FileDir,
				Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
				ContentDigest: "digest-" + ms.key, CreatedAt: at(0), UpdatedAt: at(0),
			}); err != nil {
				return err
			}
			created := domain.Model{
				ID: modelID, SourceID: srcID, DisplayName: ms.name,
				SearchKey: search.SearchKey(ms.name), State: domain.ModelPendingReview,
				RowVersion: 1, CreatedAt: at(ms.sec), UpdatedAt: at(ms.sec),
			}
			if _, err := tx.Models().Create(ctx, created); err != nil {
				return err
			}
			if len(ms.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, modelID, 1, domain.MetadataPatch{AddTags: ms.tags}, at(ms.sec)); err != nil {
					return err
				}
			}
			if err := tx.Revisions().Create(ctx, domain.ModelRevision{
				RevisionSummary: domain.RevisionSummary{
					ID: revID, ModelID: modelID, Generation: 1,
					Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
					CreatedAt:  at(ms.sec),
				},
				InputDigest: "digest-" + ms.key,
			}); err != nil {
				return err
			}
			s.revisions[ms.key] = revID
			if ms.state == domain.ModelPublished {
				if err := tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, at(ms.sec+10)); err != nil {
					return err
				}
			}
		}
		// 审计样本（顺序敏感）
		for i, action := range []string{"model.patch", "review.approve", "policy.set"} {
			if err := tx.Audit().Append(ctx, domain.AuditEvent{
				ID: domain.AuditEventID(fmt.Sprintf("aud_%d", i)), Action: action,
				ObjectType: "model", ObjectID: "mdl_miku", Detail: "", At: at(100 + i),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return s
}

// visFor 构造某个组的可见集过滤器（模拟 group-a / group-a+b / 无组）。
func visFor(s seeded, groups ...string) domain.VisibilityFilter {
	ids := make([]domain.GroupID, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, s.groups[g])
	}
	return domain.VisibilityFilter{UserID: "usr_test", Role: domain.RoleViewer, GroupIDs: ids, PolicyEpoch: 1, CatalogEpoch: 1}
}

// runScenario 在后端上跑同一组操作并返回快照。
func runScenario(t *testing.T, store app.Store) snapshot {
	t.Helper()
	ctx := context.Background()
	s := seedAll(t, store)
	snap := snapshot{
		Search:              map[string][]string{},
		Facets:              map[string]map[string]map[string]int{},
		Suggest:             map[string][]string{},
		CountVisibleWithTag: map[string]int{},
		Conflicts:           map[string]bool{},
		Jobs:                map[string]string{},
	}

	// 搜索用例：关键词（ASCII 前缀 / CJK / 混合）+ 分面组合
	type searchCase struct {
		name  string
		query string
		limit int
	}
	cases := []searchCase{
		{"all", "", 10},
		{"prefix-mik", "mik", 10},
		{"prefix-lu", "lu", 10},
		{"cjk", "初音", 10},
		{"cjk-partial", "未来", 10},
		{"mixed", "miku vocaloid", 10},
		{"one-char", "未", 10},
		{"no-hit", "zzzz", 10},
	}
	for _, sc := range cases {
		var items []string
		var facets map[string]map[string]int
		err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			spec, err := search.NewParser().Parse(sc.query, domain.Filters{}, sc.limit)
			if err != nil {
				return err
			}
			res, err := tx.Models().SearchVisible(ctx, visFor(s, "a", "b"), spec)
			if err != nil {
				return err
			}
			for _, it := range res.Items {
				items = append(items, string(it.ID))
			}
			facets = map[string]map[string]int{}
			for _, ft := range domain.FacetTypes {
				m := map[string]int{}
				for _, fc := range res.Facets.ForType(ft) {
					m[string(fc.TagID)] = fc.Count
				}
				facets[string(ft)] = m
			}
			return nil
		})
		if err != nil {
			t.Fatalf("search %q: %v", sc.name, err)
		}
		snap.Search[sc.name] = items
		snap.Facets[sc.name] = facets
	}

	// 分面筛选：author=miku（应命中 miku/fox），并验证分面自忽略
	err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		spec, err := search.NewParser().Parse("", domain.Filters{Author: []domain.TagID{"tag_author_miku"}}, 10)
		if err != nil {
			return err
		}
		res, err := tx.Models().SearchVisible(ctx, visFor(s, "a", "b"), spec)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(res.Items))
		for _, it := range res.Items {
			ids = append(ids, string(it.ID))
		}
		snap.Search["facet-author-miku"] = ids
		facets := map[string]map[string]int{}
		for _, ft := range domain.FacetTypes {
			m := map[string]int{}
			for _, fc := range res.Facets.ForType(ft) {
				m[string(fc.TagID)] = fc.Count
			}
			facets[string(ft)] = m
		}
		snap.Facets["facet-author-miku"] = facets
		return nil
	})
	if err != nil {
		t.Fatalf("facet search: %v", err)
	}

	// 标签联想
	for _, prefix := range []string{"mik", "初", "luka"} {
		var names []string
		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			sugs, err := tx.Models().SuggestVisible(ctx, visFor(s, "a", "b"), prefix, nil, 10)
			if err != nil {
				return err
			}
			for _, sg := range sugs {
				names = append(names, sg.Name)
			}
			return nil
		}); err != nil {
			t.Fatalf("suggest %q: %v", prefix, err)
		}
		snap.Suggest[prefix] = names
	}

	// 待审队列（含脱敏：group-a 看得到 rating 受限模型吗？待审条目无标签，故不脱敏）
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		items, err := tx.Models().ListPending(ctx, visFor(s, "a"), nil, 10)
		if err != nil {
			return err
		}
		for _, it := range items {
			snap.Pending = append(snap.Pending, string(it.RevisionID))
		}
		return nil
	}); err != nil {
		t.Fatalf("list pending: %v", err)
	}

	// CountVisibleWithTag
	for _, tagID := range []domain.TagID{"tag_author_miku", "tag_char_miku", "tag_custom_restricted"} {
		var n int
		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			var err error
			n, err = tx.Models().CountVisibleWithTag(ctx, visFor(s, "a"), tagID)
			return err
		}); err != nil {
			t.Fatalf("count visible with tag %s: %v", tagID, err)
		}
		snap.CountVisibleWithTag[string(tagID)] = n
	}

	// 并发控制：过期 row_version 必须 412；正确版本必须成功
	snap.Conflicts["patch-stale"] = isConflict(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, s.models["miku"], 1, domain.MetadataPatch{DisplayName: strPtr("x")}, time.Now().UTC())
		return err
	}))
	snap.Conflicts["patch-current"] = isConflict(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, s.models["miku"])
		if err != nil {
			return err
		}
		_, err = tx.Models().PatchMetadata(ctx, s.models["miku"], m.RowVersion, domain.MetadataPatch{DisplayName: strPtr("Miku Original")}, time.Now().UTC())
		return err
	}))

	// 发布代次 CAS
	snap.Conflicts["publish-stale"] = isConflict(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Publish(ctx, s.revisions["luka"], 99, time.Now().UTC())
	}))
	snap.Conflicts["publish-current"] = isConflict(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Publish(ctx, s.revisions["luka"], 1, time.Now().UTC())
	}))

	// 作业去重 + 租约
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		first, created, err := tx.Jobs().Enqueue(ctx, domain.Job{
			ID: "job_1", Kind: domain.JobScanRoot, DedupeKey: "scan:root_1",
			State: domain.JobQueued, Payload: "root_1", CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		second, created2, err := tx.Jobs().Enqueue(ctx, domain.Job{
			ID: "job_2", Kind: domain.JobScanRoot, DedupeKey: "scan:root_1",
			State: domain.JobQueued, Payload: "root_1", CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		snap.Jobs["dedupe-first-created"] = boolStr(created)
		snap.Jobs["dedupe-second-created"] = boolStr(created2)
		snap.Jobs["dedupe-same-id"] = boolStr(first == second && first == "job_1")
		return nil
	}); err != nil {
		t.Fatalf("jobs enqueue: %v", err)
	}

	claim := func(owner string, at time.Time) *domain.Job {
		var got *domain.Job
		_ = store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			j, err := tx.Jobs().Claim(ctx, owner, at, time.Minute)
			if err != nil {
				return err
			}
			got = j
			return nil
		})
		return got
	}
	now := time.Now().UTC()
	claimed := claim("owner-1", now)
	snap.Jobs["claim-owner"] = jobOwner(claimed)
	snap.Jobs["claim-empty-second"] = boolStr(claim("owner-2", now) == nil)
	// 旧 owner 不能完成任务
	snap.Conflicts["finish-stale-owner"] = isConflict(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Jobs().Finish(ctx, "job_1", "owner-2", domain.JobSucceeded, "", now)
	}))
	snap.Jobs["finish-current-owner"] = boolStr(store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Jobs().Finish(ctx, "job_1", "owner-1", domain.JobSucceeded, "", now)
	}) == nil)

	// 审计顺序
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		events, err := tx.Audit().List(ctx, domain.AuditFilter{Limit: 10})
		if err != nil {
			return err
		}
		for _, ev := range events {
			snap.Audit = append(snap.Audit, ev.Action)
		}
		return nil
	}); err != nil {
		t.Fatalf("audit list: %v", err)
	}

	return snap
}

// TestBackendsBehaveIdentically 是迁移的核心证据：两个后端在相同输入下快照必须完全一致。
func TestBackendsBehaveIdentically(t *testing.T) {
	backends := openBackends(t)
	results := map[string]snapshot{}
	for _, b := range backends {
		results[b.name] = runScenario(t, b.store)
	}
	if len(backends) != 2 {
		t.Fatalf("expected sqlite and mariadb backends, got %d", len(backends))
	}
	a, b := results["sqlite"], results["mariadb"]

	// 先把结果整理成稳定形式再比，避免 map 顺序影响。
	if eq, diff := equalSnapshots(a, b); !eq {
		t.Fatalf("sqlite 与 mariadb 行为不一致：%s", diff)
	}
}

// equalSnapshots 逐字段比较并返回第一处差异的可读描述。
func equalSnapshots(a, b snapshot) (bool, string) {
	norm := func(s snapshot) map[string]any {
		out := map[string]any{}
		for k, v := range s.Search {
			ids := append([]string{}, v...)
			sort.Strings(ids)
			out["search."+k] = ids
		}
		for k, v := range s.Facets {
			inner := map[string]map[string]int{}
			for ft, counts := range v {
				cp := map[string]int{}
				for tid, n := range counts {
					cp[tid] = n
				}
				inner[ft] = cp
			}
			out["facets."+k] = inner
		}
		for k, v := range s.Suggest {
			names := append([]string{}, v...)
			sort.Strings(names)
			out["suggest."+k] = names
		}
		pending := append([]string{}, s.Pending...)
		sort.Strings(pending)
		out["pending"] = pending
		out["counts"] = s.CountVisibleWithTag
		out["conflicts"] = s.Conflicts
		out["jobs"] = s.Jobs
		out["audit"] = s.Audit
		return out
	}
	am, bm := norm(a), norm(b)
	var diffs []string
	keys := make([]string, 0, len(am))
	for k := range am {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !reflect.DeepEqual(am[k], bm[k]) {
			aj, _ := json.Marshal(am[k])
			bj, _ := json.Marshal(bm[k])
			diffs = append(diffs, fmt.Sprintf("%s: sqlite=%s mariadb=%s", k, aj, bj))
		}
	}
	if len(diffs) == 0 {
		return true, ""
	}
	return false, strings.Join(diffs, "\n  ")
}

// ---- 小工具 ----

func strPtr(s string) *string { return &s }

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func jobOwner(j *domain.Job) string {
	if j == nil {
		return ""
	}
	return j.LeaseOwner
}

// isConflict 判断一次操作是否以「前置条件失败」结束。
func isConflict(err error) bool {
	return err != nil && (reflect.DeepEqual(err, domain.ErrPreconditionFailed) || containsErr(err, domain.ErrPreconditionFailed))
}

func containsErr(err, target error) bool {
	for e := err; e != nil; {
		if e == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := e.(unwrapper)
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// mysqlUser 从 DSN 里取出用户名（GRANT 语句需要它）。
func mysqlUser(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse base DSN: %v", err)
	}
	if cfg.User == "" {
		t.Fatal("YMM_DB_DSN 里没有用户名")
	}
	return cfg.User
}

// TestScenarioHasExpectedSemantics 用**独立于实现**的期望值锚定语义，
// 防止「两个后端都算错成一样」的假通过（等价性本身不能证明正确性）。
func TestScenarioHasExpectedSemantics(t *testing.T) {
	store := openSQLite(t)
	s := runScenario(t, store)

	// 已发布 4 个（miku/luka/fox/初音），pending 的不在可见集内
	if got := len(s.Search["all"]); got != 4 {
		t.Fatalf("all: %d models visible, want 4 (pending 不应可见)", got)
	}
	// ASCII 词前缀
	if got := len(s.Search["prefix-mik"]); got != 1 {
		t.Fatalf("prefix-mik: %d hits, want 1 (Miku Original)", got)
	}
	// CJK 字面：初音未来 二号 应命中
	if got := len(s.Search["cjk"]); got == 0 {
		t.Fatal("cjk: 「初音」应至少命中 1 个模型")
	}
	// 单字短词（sqlite 走 LIKE，mariadb 走 1-gram）
	if got := len(s.Search["one-char"]); got == 0 {
		t.Fatal("one-char: 「狐」应命中「初音未来 二号」（单字走 LIKE/1-gram 分支）")
	}
	// 无命中
	if got := len(s.Search["no-hit"]); got != 0 {
		t.Fatalf("no-hit: %d hits, want 0", got)
	}
	// 分面筛选：author=miku → miku 与 fox
	if got := len(s.Search["facet-author-miku"]); got != 2 {
		t.Fatalf("facet-author-miku: %d hits, want 2", got)
	}
	// 分面计数：author 分面里 Miku 的计数应为 2
	if got := s.Facets["all"]["author"]["tag_author_miku"]; got != 2 {
		t.Fatalf("author facet count(miku)=%d, want 2", got)
	}
	// 分面自忽略：筛选 author=miku 后，author 分面计数不变（仍是 2）
	if got := s.Facets["facet-author-miku"]["author"]["tag_author_miku"]; got != 2 {
		t.Fatalf("facet self-ignore broken: author count=%d, want 2", got)
	}
	// 联想
	if got := s.Suggest["mik"]; len(got) == 0 {
		t.Fatal("suggest: 前缀 mik 应至少返回 1 个标签")
	}
	// 可见集计数
	if got := s.CountVisibleWithTag["tag_author_miku"]; got != 2 {
		t.Fatalf("count visible with tag(miku)=%d, want 2", got)
	}
	// 并发控制
	for _, k := range []string{"patch-stale", "publish-stale", "finish-stale-owner"} {
		if !s.Conflicts[k] {
			t.Fatalf("conflict %s: 期望返回前置条件失败", k)
		}
	}
	for _, k := range []string{"patch-current", "publish-current"} {
		if s.Conflicts[k] {
			t.Fatalf("conflict %s: 期望成功，实际被判为冲突", k)
		}
	}
	// 队列
	if s.Jobs["dedupe-same-id"] != "true" {
		t.Fatalf("dedupe: 同 dedupe_key 应返回同一作业 ID，got %+v", s.Jobs)
	}
	if s.Jobs["finish-current-owner"] != "true" {
		t.Fatalf("finish: 当前 owner 应能完成作业，got %+v", s.Jobs)
	}
	// 审计：按 at DESC, id ASC（seed 时写入 3 条，动作倒序）
	want := []string{"policy.set", "review.approve", "model.patch"}
	if len(s.Audit) != len(want) {
		t.Fatalf("audit len=%d want %d (%v)", len(s.Audit), len(want), s.Audit)
	}
	for i := range want {
		if s.Audit[i] != want[i] {
			t.Fatalf("audit[%d]=%q want %q (all=%v)", i, s.Audit[i], want[i], s.Audit)
		}
	}
}
