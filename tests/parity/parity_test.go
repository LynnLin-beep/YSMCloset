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
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/modelversion"
	"github.com/ysm-model-manager/ymm/internal/persistence/mariadb"
	"github.com/ysm-model-manager/ymm/internal/persistence/sqlite"
	"github.com/ysm-model-manager/ymm/internal/search"
	"github.com/ysm-model-manager/ymm/tests/testdb"
)

// backend 是一个已打开、已迁移、空的存储实现。
//
// raw 是**同一库的直连**（不经适配器）：组标签索引（model_group_tags）是内部派生表，
// 没有端口 API，而 parity 要求"两后端的索引快照逐条相等"，只能在 SQL 层读。
// 用直连而不是给端口加测试专用方法，是为了不让测试需要的东西长进生产接口。
type backend struct {
	name  string
	store app.Store
	raw   *sql.DB
}

// openBackends 返回可用的后端列表；MariaDB 不可用时**失败**而不是跳过，
// 否则「等价性」在最需要它的机器上会静默消失。
func openBackends(t *testing.T) []backend {
	t.Helper()
	return []backend{openSQLiteBackend(t), openMariaDBBackend(t)}
}

func openSQLiteBackend(t *testing.T) backend {
	t.Helper()
	path := filepath.Join(t.TempDir(), "parity.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("sqlite open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sqlite raw open: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return backend{name: "sqlite", store: db, raw: raw}
}

func openMariaDBBackend(t *testing.T) backend {
	t.Helper()
	dsn := testdb.Create(t)
	db, err := mariadb.Open(dsn)
	if err != nil {
		t.Fatalf("mariadb open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("mariadb raw open: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return backend{name: "mariadb", store: db, raw: raw}
}

// replaceDBName 把 DSN 里的库名替换成 name。

// snapshot 是可比较的行为快照。
type snapshot struct {
	// Search 结果按「查询名 -> 命中模型 ID 列表」
	Search map[string][]string `json:"search"`
	// Facets 按「查询名 -> 分面类型 -> 标签ID -> 计数」
	Facets map[string]map[string]map[string]int `json:"facets"`
	// Rows 按「查询名 -> 每行的组/版本/备注字段」，行格式见 modelRowString。
	//
	// 这是版本组（ADR 0003）的逐字段证据：groupKey/groupTitle/versionLabel/
	// versionSort/versionCount/notes 必须两边完全一致，否则"收敛"只是看起来一样。
	//
	// 值用 " > " 串接**而不是切片**：列表顺序（updated_at DESC）本身是语义，
	// 排序后再比会把"代表版本排第几"这块证据丢掉。
	Rows map[string]string `json:"rows"`
	// Versions 按「模型ID@可见性」-> 同组可见版本（见 versionString，顺序 = 版本号降序）。
	Versions map[string]string `json:"versions"`
	// Details 按「模型ID@可见性」-> 详情的组/版本字段（见 detailString）。
	Details map[string]string `json:"details"`
	// Groups 是组仓储的对外视图（每行见 groupString，顺序 = created_at, id）。
	Groups []string `json:"groups"`
	// GroupOps 记录组仓储的操作结果（Ensure 幂等 / 改名置 manual / 成员顺序）。
	GroupOps map[string]string `json:"groupOps"`
	// NotesOps 记录备注三态（nil 不改 / "" 清空 / 有值覆盖）的结果。
	NotesOps map[string]string `json:"notesOps"`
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
	// Roots 记录根目录关键开关（跨适配器必须一致：trusted / filenameTags / downloadEnabled）
	Roots []string `json:"roots"`
}

// modelRowString 把一条列表行压成可比较字符串（顺序无关的集合比对）。
//
// 字段顺序固定：id|groupKey|groupTitle|versionLabel|versionSort|versionCount|notes。
func modelRowString(it domain.ModelSummary) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d|%d|%s",
		it.ID, it.GroupKey, it.GroupTitle, it.VersionLabel, it.VersionSort, it.VersionCount, it.Notes)
}

// versionString 把一条版本压成可比较字符串：modelId|label|sort|isCurrent|notes。
func versionString(v domain.ModelVersion) string {
	return fmt.Sprintf("%s|%s|%d|%t|%s", v.ModelID, v.VersionLabel, v.VersionSort, v.IsCurrent, v.Notes)
}

// detailString 把详情的组/版本字段压成可比较字符串（组本身只比标题与成员数：
// 组 id 由实现派生，不属于对外语义，虽然两个适配器目前用同一个派生式）。
func detailString(d *domain.ModelDetail) string {
	group := "-"
	if d.Group != nil {
		group = fmt.Sprintf("%s/%d", d.Group.Title, d.Group.MemberCount)
	}
	return fmt.Sprintf("%s|%s|%s|%d|%d|%s|%s",
		d.GroupKey, d.GroupTitle, d.VersionLabel, d.VersionSort, d.VersionCount, d.Notes, group)
}

// groupString 把一条组压成可比较字符串：groupKey|title|manual|memberCount。
func groupString(g domain.ModelGroup) string {
	return fmt.Sprintf("%s|%s|%t|%d", g.GroupKey, g.Title, g.Manual, g.MemberCount)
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
		//
		// tag_rating_strict 只授权给组 a：用来造"只有非代表版本可见"的场景
		// （Restricted Set 3.0 挂它 → 对只属于组 b 的主体不可见，代表版本因此下移）。
		tags := []domain.Tag{
			{ID: "tag_author_miku", Type: domain.TagAuthor, Name: "Miku", Canonical: "miku"},
			{ID: "tag_author_luka", Type: domain.TagAuthor, Name: "Luka", Canonical: "luka"},
			{ID: "tag_work_vocaloid", Type: domain.TagWork, Name: "Vocaloid", Canonical: "vocaloid"},
			{ID: "tag_char_miku", Type: domain.TagCharacter, Name: "初音未来", Canonical: "初音未来"},
			{ID: "tag_rating_all", Type: domain.TagRating, Name: "all-ages", Canonical: "all-ages"},
			{ID: "tag_rating_strict", Type: domain.TagRating, Name: "18+", Canonical: "18+"},
			{ID: "tag_custom_restricted", Type: domain.TagCustom, Name: "restricted", Canonical: "restricted"},
		}
		for _, tg := range tags {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		// 三个受限标签策略：rating-all→a，rating-strict→a，custom→a+b
		if err := tx.Policies().Set(ctx, "tag_rating_all", []domain.GroupID{s.groups["a"]}, base); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, "tag_rating_strict", []domain.GroupID{s.groups["a"]}, base); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, "tag_custom_restricted", []domain.GroupID{s.groups["a"], s.groups["b"]}, base); err != nil {
			return err
		}
		// 根与来源
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root_1", Path: "/fixtures", Label: "f", Enabled: true, Trusted: true, FilenameTags: true, CreatedAt: base}); err != nil {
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
		// 版本组样本（ADR 0003）。三组场景，都是"两个后端必须给出同一答案"的地方：
		//
		//  1) Nendoroid 1.0 / 1.9 / 1.10：同组三版本。**1.10 的 updated_at 最旧**，
		//     所以代表版本只能是 1.10（版本号第一级），versionCount = 3；
		//  2) Solo Model：未分组，groupKey = "model:mdl_solo"、versionCount = 1；
		//  3) Restricted Set 1.0 / 2.0 / 3.0：3.0（代表版本）挂只允许组 a 的受限标签，
		//     对只看得到组 b 的主体不可见 → 代表版本下移到 2.0、versionCount = 2，
		//     且 2.0 上的 Luka 标签**只有**在这个可见性下才进分面（设计稿 §4.4 第 2 条）。
		//
		// 版本号与组键一律来自 modelversion.Parse：与 ingest 用同一份判定，避免
		// "测试自己发明的组键"掩盖适配器的差异。
		type versionSeed struct {
			key   string
			base  string
			sec   int
			tags  []domain.TagID
			notes *string
			// group=false 表示未分组：不调 AssignGroup，行保持 group_id NULL。
			group bool
		}
		note := "引擎要求：YSM mod ≥ 2.5"
		versionSeeds := []versionSeed{
			{"nendo_v10", "Nendoroid 1.0", 20, nil, nil, true},
			{"nendo_v19", "Nendoroid 1.9", 21, nil, &note, true},
			{"nendo_v110", "Nendoroid 1.10", 19, nil, nil, true}, // 版本号最高、updated_at 最旧
			{"restrict_v10", "Restricted Set 1.0", 30, nil, nil, true},
			{"restrict_v20", "Restricted Set 2.0", 31, []domain.TagID{"tag_author_luka"}, nil, true},
			{"restrict_v30", "Restricted Set 3.0", 32, []domain.TagID{"tag_rating_strict"}, nil, true},
			{"solo", "Solo Model", 40, nil, nil, false},
			// 人工并入样本：lock_v10 会被 AssignMembers(locked=true) 标记为人工归属。
			{"lock_v10", "Locked Set 1.0", 50, nil, nil, true},
			{"lock_v20", "Locked Set 2.0", 51, nil, nil, true},
		}
		for _, vs := range versionSeeds {
			parsed := modelversion.Parse(modelversion.DefaultPolicy(), vs.base)
			srcID := domain.SourceID("src_" + vs.key)
			modelID := domain.ModelID("mdl_" + vs.key)
			revID := domain.RevisionID("rev_" + vs.key)
			s.sources[vs.key] = srcID
			s.models[vs.key] = modelID
			if _, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: srcID, RootID: "root_1", RelPath: vs.key, FileKind: domain.FileDir,
				Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
				ContentDigest: "digest-" + vs.key, CreatedAt: at(0), UpdatedAt: at(0),
			}); err != nil {
				return err
			}
			if _, err := tx.Models().Create(ctx, domain.Model{
				ID: modelID, SourceID: srcID, DisplayName: parsed.Title,
				SearchKey: search.SearchKey(parsed.Title), State: domain.ModelPendingReview,
				RowVersion: 1, CreatedAt: at(vs.sec), UpdatedAt: at(vs.sec),
			}); err != nil {
				return err
			}
			if len(vs.tags) > 0 || vs.notes != nil {
				patch := domain.MetadataPatch{AddTags: vs.tags, Notes: vs.notes}
				if _, err := tx.Models().PatchMetadata(ctx, modelID, 1, patch, at(vs.sec)); err != nil {
					return err
				}
			}
			if err := tx.Revisions().Create(ctx, domain.ModelRevision{
				RevisionSummary: domain.RevisionSummary{
					ID: revID, ModelID: modelID, Generation: 1,
					Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
					CreatedAt:  at(vs.sec),
				},
				InputDigest: "digest-" + vs.key,
			}); err != nil {
				return err
			}
			s.revisions[vs.key] = revID
			if err := tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, at(vs.sec+10)); err != nil {
				return err
			}
			if vs.group {
				// 组归属走 ingest 的同一条路径。
				if err := tx.Models().AssignGroup(ctx, modelID, parsed.GroupKey, parsed.Title,
					parsed.VersionLabel, parsed.VersionSort, at(vs.sec+10)); err != nil {
					return err
				}
			}
		}
		// 人工并入（spec §9 的唯一人工入口）：把 lock_v10 的归属钉成 locked=1。
		// 没有这一行，"空组键不得抹掉人工并入"这条语义在两个后端上就无从比对。
		lockedParsed := modelversion.Parse(modelversion.DefaultPolicy(), "Locked Set 1.0")
		lockedGroup, err := tx.Groups().Ensure(ctx, lockedParsed.GroupKey, lockedParsed.Title, at(50))
		if err != nil {
			return err
		}
		if err := tx.Groups().AssignMembers(ctx, lockedGroup.ID,
			[]domain.ModelID{s.models["lock_v10"]}, true, at(50)); err != nil {
			return err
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
		Rows:                map[string]string{},
		Versions:            map[string]string{},
		Details:             map[string]string{},
		GroupOps:            map[string]string{},
		NotesOps:            map[string]string{},
		Suggest:             map[string][]string{},
		CountVisibleWithTag: map[string]int{},
		Conflicts:           map[string]bool{},
		Jobs:                map[string]string{},
	}

	// runSearch 跑一次 SearchVisible，把 ID 列表 / 逐行字段 / 分面写进快照。
	//
	// 三样都取自**同一次**调用：等价性不能靠"分别查三次刚好一样"来证明，
	// 列表条数与分面计数是否同源本身就是语义（ADR 0003 §3）。
	runSearch := func(name string, vis domain.VisibilityFilter, spec domain.SearchSpec) {
		t.Helper()
		var (
			ids    []string
			rows   []string
			facets map[string]map[string]int
		)
		err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			res, err := tx.Models().SearchVisible(ctx, vis, spec)
			if err != nil {
				return err
			}
			for _, it := range res.Items {
				ids = append(ids, string(it.ID))
				rows = append(rows, modelRowString(it))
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
			t.Fatalf("search %q: %v", name, err)
		}
		snap.Search[name] = ids
		snap.Rows[name] = strings.Join(rows, " > ")
		snap.Facets[name] = facets
	}

	parse := func(query string, filters domain.Filters) domain.SearchSpec {
		t.Helper()
		spec, err := search.NewParser().Parse(query, filters, 10)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		return spec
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
		runSearch(sc.name, visFor(s, "a", "b"), parse(sc.query, domain.Filters{}))
	}

	// 分面筛选：author=miku（应命中 miku/fox），并验证分面自忽略
	runSearch("facet-author-miku", visFor(s, "a", "b"),
		parse("", domain.Filters{Author: []domain.TagID{"tag_author_miku"}}))

	// 逐版本模式（?grouped=false 的等价物）：每行 versionCount 恒为 1，
	// 分面按版本计数 —— 这是与默认收敛并存的兼容路径（设计稿 §4.4 第 1 条）。
	runSearch("ungrouped-all", visFor(s, "a", "b"),
		domain.SearchSpec{Limit: 10, Ungrouped: true})

	// 只有组 b 的主体：Restricted Set 3.0（代表版本）挂只允许组 a 的受限标签 →
	// 收敛在**可见性之后**，代表版本下移到 2.0、versionCount = 2；
	// 且 2.0 上的 Luka 标签只有在这条可见性下才进分面（设计稿 §4.4 第 2 条）。
	runSearch("vis-b-all", visFor(s, "b"), domain.SearchSpec{Limit: 10})

	// 同组可见版本列表：顺序（版本号降序）、IsCurrent、备注都要一致。
	captureVersions := func(key string, vis domain.VisibilityFilter, id domain.ModelID) {
		t.Helper()
		var out []string
		err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			versions, err := tx.Models().Versions(ctx, vis, id)
			if err != nil {
				return err
			}
			for _, v := range versions {
				out = append(out, versionString(v))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("versions %s: %v", key, err)
		}
		snap.Versions[key] = strings.Join(out, " > ")
	}
	captureVersions("nendo_v19", visFor(s, "a", "b"), s.models["nendo_v19"])
	captureVersions("nendo_v19@vis-b", visFor(s, "b"), s.models["nendo_v19"])
	captureVersions("restrict_v30@vis-b", visFor(s, "b"), s.models["restrict_v30"])

	// 详情的组字段：groupKey/groupTitle/versionLabel/versionSort/versionCount/notes
	// 与所属组（标题 + 成员数）必须逐字段一致。
	captureDetail := func(key string, vis domain.VisibilityFilter, id domain.ModelID) {
		t.Helper()
		err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			detail, err := tx.Models().Detail(ctx, vis, id)
			if err != nil {
				return err
			}
			snap.Details[key] = detailString(detail)
			return nil
		})
		if err != nil {
			t.Fatalf("detail %s: %v", key, err)
		}
	}
	captureDetail("nendo_v19", visFor(s, "a", "b"), s.models["nendo_v19"])
	captureDetail("solo", visFor(s, "a", "b"), s.models["solo"])
	captureDetail("restrict_v20@vis-b", visFor(s, "b"), s.models["restrict_v20"])

	// 人工并入（group_locked=1）的版本：空组键的自动重扫**不得**把它移出组。
	//
	// T3 fix round（644f51e）的语义：锁定行的 detach 是"三列全不动"的无操作，
	// 未锁定行照旧解除归属，缺行仍是 ErrNotFound。三个结果都必须两端一致：
	//   - lock_v10（locked=1，1.0）+ 空组键 → 仍在 locked_set 组里、仍带 1.0；
	//   - lock_v20（locked=0，2.0）+ 空组键 → 退成自成一组、版本号清空；
	//   - 缺行 → ErrNotFound（不能把"被锁定"误报成 404，也不能反过来）。
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		// 先来一次"锁定行被重扫到新版本号"：锁定行只跟版本号，不改归属，
		// 也**不得**在组表里留下任何东西。
		//
		// 这里**故意用一个新的组键**（`fresh locked key`）：若实现先 `Ensure` 再靠
		// `CASE WHEN group_locked = 1` 保住 group_id，就会多出一个 0 成员的自动组，
		// `Groups` 快照随之多一条——这正是 T5 回填暴露的坏状态，两后端都必须不犯。
		if err := tx.Models().AssignGroup(ctx, s.models["lock_v10"], "fresh locked key", "Fresh Locked",
			"1.5", 1_000_500_000_000, time.Now().UTC()); err != nil {
			return err
		}
		rescanned, err := tx.Models().Detail(ctx, visFor(s, "a", "b"), s.models["lock_v10"])
		if err != nil {
			return err
		}
		snap.GroupOps["locked-rescan"] = detailString(rescanned)

		if err := tx.Models().AssignGroup(ctx, s.models["lock_v10"], "  ", "ignored", "", 0, time.Now().UTC()); err != nil {
			return err
		}
		if err := tx.Models().AssignGroup(ctx, s.models["lock_v20"], "", "ignored", "", 0, time.Now().UTC()); err != nil {
			return err
		}
		missingErr := tx.Models().AssignGroup(ctx, "mdl_missing", "", "", "", 0, time.Now().UTC())
		snap.GroupOps["detach-missing"] = boolStr(errors.Is(missingErr, domain.ErrNotFound))

		res, err := tx.Models().SearchVisible(ctx, visFor(s, "a", "b"), domain.SearchSpec{Limit: 10})
		if err != nil {
			return err
		}
		rows := make([]string, 0, len(res.Items))
		for _, it := range res.Items {
			rows = append(rows, modelRowString(it))
		}
		snap.Rows["after-detach"] = strings.Join(rows, " > ")
		return nil
	}); err != nil {
		t.Fatalf("detach parity: %v", err)
	}

	// 组仓储（app.GroupRepo）：List 的对外视图、Ensure 幂等、Members 全量口径、Rename 置 manual。
	//
	// 放在上面所有读路径之后：Rename 会改组标题，先改名再读列表就测不出"自动分组
	// 不覆盖人工标题"以外的差异了（这里要的是两条路径各自的原始值）。
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		groups, err := tx.Groups().List(ctx)
		if err != nil {
			return err
		}
		byKey := map[string]domain.ModelGroupID{}
		lines := make([]string, 0, len(groups))
		for _, g := range groups {
			lines = append(lines, groupString(g))
			byKey[g.GroupKey] = g.ID
		}
		snap.Groups = lines

		nendoID, ok := byKey["nendoroid"]
		if !ok {
			return fmt.Errorf("group nendoroid missing from List: %v", lines)
		}
		// 重复 Ensure：同一组键必须回同一个 id，且**不覆盖**已有标题。
		again, err := tx.Groups().Ensure(ctx, "nendoroid", "ignored title", time.Now().UTC())
		if err != nil {
			return err
		}
		snap.GroupOps["ensure-same-id"] = boolStr(again.ID == nendoID)
		snap.GroupOps["ensure-kept-title"] = boolStr(again.Title == "Nendoroid")

		// Members 是管理端口径：全量成员、按版本号降序、versionCount 为全量成员数。
		members, err := tx.Groups().Members(ctx, nendoID)
		if err != nil {
			return err
		}
		mlines := make([]string, 0, len(members))
		for _, m := range members {
			mlines = append(mlines, modelRowString(m))
		}
		snap.GroupOps["members"] = strings.Join(mlines, " > ")

		// Rename 置 manual=1（人工命名后自动分组不再覆盖）。
		if err := tx.Groups().Rename(ctx, nendoID, "Nendoroid Renamed", time.Now().UTC()); err != nil {
			return err
		}
		renamed, err := tx.Groups().Get(ctx, nendoID)
		if err != nil {
			return err
		}
		snap.GroupOps["after-rename"] = groupString(*renamed)
		return nil
	}); err != nil {
		t.Fatalf("group repo parity: %v", err)
	}

	// 备注三态（ADR 0003 §5）：有值覆盖 / nil 不改 / "" 清空。
	// 每一步都用同一个事务读回详情，证明"写入 → 读取"闭环两个后端一致。
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		states := make([]string, 0, 4)
		step := func(label string, notes *string) error {
			m, err := tx.Models().Get(ctx, s.models["nendo_v19"])
			if err != nil {
				return err
			}
			if _, err := tx.Models().PatchMetadata(ctx, m.ID, m.RowVersion,
				domain.MetadataPatch{Notes: notes}, time.Now().UTC()); err != nil {
				return err
			}
			detail, err := tx.Models().Detail(ctx, visFor(s, "a", "b"), m.ID)
			if err != nil {
				return err
			}
			states = append(states, label+"="+detail.Notes)
			return nil
		}
		if err := step("set", strPtr("ysms >= 2.0")); err != nil {
			return err
		}
		if err := step("nil", nil); err != nil { // 必须保留上一步的值
			return err
		}
		if err := step("clear", strPtr("")); err != nil {
			return err
		}
		if err := step("overwrite", strPtr("ysms >= 3.0")); err != nil {
			return err
		}
		snap.NotesOps["states"] = strings.Join(states, " > ")
		return nil
	}); err != nil {
		t.Fatalf("notes three states parity: %v", err)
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

	// 根目录开关（trusted / filenameTags / downloadEnabled 跨适配器必须一致）
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		roots, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		for _, r := range roots {
			// downloadEnabled 也必须一致：Create 有意不写该列、依赖 DDL 默认 1，
			// 两个后端的默认值不同就会让"新建根是否允许下载"随后端漂移。
			snap.Roots = append(snap.Roots, fmt.Sprintf("%s|enabled=%t|trusted=%t|filenameTags=%t|downloadEnabled=%t",
				r.ID, r.Enabled, r.Trusted, r.FilenameTags, r.DownloadEnabled))
		}
		return nil
	}); err != nil {
		t.Fatalf("list roots: %v", err)
	}

	// 逐根下载开关的写入路径（SetDownloadEnabled）也要两端一致。
	if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().SetDownloadEnabled(ctx, "root_1", false); err != nil {
			return err
		}
		root, err := tx.Roots().Get(ctx, "root_1")
		if err != nil {
			return err
		}
		snap.Roots = append(snap.Roots, fmt.Sprintf("after-set|downloadEnabled=%t", root.DownloadEnabled))
		if err := tx.Roots().SetDownloadEnabled(ctx, "root_missing", false); !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("missing root err = %v, want ErrNotFound", err)
		}
		snap.Roots = append(snap.Roots, "missing-root|ErrNotFound")
		// 复原，避免影响后续断言（本快照之后没有读根的步骤，这里只是保持幂等语义）。
		return tx.Roots().SetDownloadEnabled(ctx, "root_1", true)
	}); err != nil {
		t.Fatalf("set download enabled: %v", err)
	}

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
		// 版本组相关快照：Rows/Versions 的值已经按"返回顺序"拼成字符串（顺序本身是语义），
		// 因此这里不做排序；GroupOps/NotesOps 是 map，比较时由 DeepEqual 逐键处理。
		for k, v := range s.Rows {
			out["rows."+k] = v
		}
		for k, v := range s.Versions {
			out["versions."+k] = v
		}
		for k, v := range s.Details {
			out["details."+k] = v
		}
		out["groups"] = s.Groups
		out["groupOps"] = s.GroupOps
		out["notesOps"] = s.NotesOps
		out["counts"] = s.CountVisibleWithTag
		out["conflicts"] = s.Conflicts
		out["jobs"] = s.Jobs
		out["audit"] = s.Audit
		out["roots"] = s.Roots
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

// splitRows 把 "a|b > c|d" 形式的行串拆成 [][]string（快照里的 Rows/Versions 用这个格式）。
func splitRows(joined string) [][]string {
	if strings.TrimSpace(joined) == "" {
		return nil
	}
	parts := strings.Split(joined, " > ")
	out := make([][]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.Split(p, "|"))
	}
	return out
}

// rowOf 取出第一列等于 id 的那一行；不存在即失败（调用方断言"必须有"）。
func rowOf(t *testing.T, joined, id string) []string {
	t.Helper()
	for _, row := range splitRows(joined) {
		if len(row) > 0 && row[0] == id {
			return row
		}
	}
	t.Fatalf("row %s missing from %q", id, joined)
	return nil
}

// rowsWithPrefix 返回第一列以 prefix 开头的所有行。
func rowsWithPrefix(joined, prefix string) [][]string {
	var out [][]string
	for _, row := range splitRows(joined) {
		if len(row) > 0 && strings.HasPrefix(row[0], prefix) {
			out = append(out, row)
		}
	}
	return out
}

// assertFields 逐字段核对一行（map 的键是列号，避免"按位置数错"）。
func assertFields(t *testing.T, row []string, want map[int]string) {
	t.Helper()
	for idx, wantVal := range want {
		if idx >= len(row) {
			t.Fatalf("row %v has no column %d (want %q)", row, idx, wantVal)
		}
		if row[idx] != wantVal {
			t.Fatalf("row %v: column %d = %q, want %q", row, idx, row[idx], wantVal)
		}
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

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

// TestScenarioHasExpectedSemantics 用**独立于实现**的期望值锚定语义，
// 防止「两个后端都算错成一样」的假通过（等价性本身不能证明正确性）。
func TestScenarioHasExpectedSemantics(t *testing.T) {
	b := openSQLiteBackend(t)
	s := runScenario(t, b.store)

	// 收敛后可见 8 行（每"组"一行，不是每个版本一行）：
	//   miku / luka / fox / 初音 各 1（各自成组）
	// + Nendoroid 1.0/1.9/1.10 收敛成 1 行
	// + Solo Model（未分组）1 行
	// + Restricted Set 1.0/2.0/3.0 收敛成 1 行
	// + Locked Set 1.0/2.0 收敛成 1 行
	// pending 的不在可见集内，也不参与收敛。
	if got := len(s.Search["all"]); got != 8 {
		t.Fatalf("all: %d rows visible, want 8 (4 个单版本 + 3 组 + 1 未分组；pending 不可见)", got)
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

	// ---- 版本组（ADR 0003）：独立于实现的期望值 ----
	//
	// 这些断言与适配器的 SQL 写法无关，只描述"对外应该是什么"：
	// 两个后端一起算错也能被这里挡住（equalSnapshots 只能证明"两边一样"）。

	// 同组三版本 → 一行；代表版本按**版本号**最大（1.10），versionCount = 可见版本数 3。
	// Nendoroid 1.10 的 updated_at 是三个版本里最旧的，所以若实现按"最新更新"选代表，
	// 这里会看到 1.0 而不是 1.10。
	nendo := rowOf(t, s.Rows["all"], "mdl_nendo_v110")
	assertFields(t, nendo, map[int]string{
		1: "nendoroid",     // groupKey（归一后）
		2: "Nendoroid",     // groupTitle（原始写法）
		3: "1.10",          // versionLabel
		4: "1000010000000", // versionSort：1e12 + 10*1e6（数值键，1.10 > 1.9）
		5: "3",             // versionCount
	})

	// 未分组模型：groupKey = "model:<id>"、groupTitle = display_name、无版本号、count 1。
	solo := rowOf(t, s.Rows["all"], "mdl_solo")
	assertFields(t, solo, map[int]string{
		1: "model:mdl_solo",
		2: "Solo Model",
		3: "",
		4: "0",
		5: "1",
	})

	// 受限样本（组 a+b 全可见）：代表版本是 3.0，三个版本都可见。
	restrictAll := rowOf(t, s.Rows["all"], "mdl_restrict_v30")
	assertFields(t, restrictAll, map[int]string{
		1: "restricted_set",
		2: "Restricted Set",
		3: "3.0",
		5: "3",
	})

	// 只有非代表版本可见的场景（主体只属于组 b）：3.0 挂着只允许组 a 的受限标签 →
	// 可见性过滤在收敛之前发生，所以代表版本下移到 2.0，versionCount 只数可见的 2 个。
	if got := len(s.Search["vis-b-all"]); got != 8 {
		t.Fatalf("vis-b-all: %d rows, want 8（3.0 被 ACL 挡掉，组仍在，只是代表版本换了）", got)
	}
	restrictVisB := rowOf(t, s.Rows["vis-b-all"], "mdl_restrict_v20")
	assertFields(t, restrictVisB, map[int]string{
		1: "restricted_set",
		3: "2.0",
		5: "2", // 只数可见版本：1.0 与 2.0
	})
	if rows := rowsWithPrefix(s.Rows["vis-b-all"], "mdl_restrict_v30"); len(rows) != 0 {
		t.Fatalf("vis-b-all: 受限版本 3.0 不应对组 b 出现，got %v", rows)
	}
	// 分面计数口径（round 13）：**「加上这个筛选会得到多少个组」**——
	// 统计对象是未收敛的可见集，按组键去重（筛选在收敛之前生效，见 facetCounts）。
	//  - 组 a+b：restrict 2.0 不是代表版本，但它挂着 Luka；按口径它算 1 个组
	//    （restricted_set），加上 mdl_luka 自己 = 2。旧口径（只数代表版本）会给 1，
	//    可点下去筛 Luka 明明能筛出 2 行——徽标与结果自相矛盾。
	//  - 只有组 b：2.0 成了代表版本，但结论不变：mdl_luka + restricted_set = 2。
	if got := s.Facets["all"]["author"]["tag_author_luka"]; got != 2 {
		t.Fatalf("facet(author=luka) in collapsed all = %d, want 2（按组计数：luka + restricted_set）", got)
	}
	if got := s.Facets["vis-b-all"]["author"]["tag_author_luka"]; got != 2 {
		t.Fatalf("facet(author=luka) for group-b viewer = %d, want 2（luka + restricted_set）", got)
	}
	// 年龄分级分面：3.0 挂着 18+（代表版本）→ 计数 1；对组 b 主体 3.0 不可见 → 空。
	if got := s.Facets["all"]["rating"]["tag_rating_strict"]; got != 1 {
		t.Fatalf("facet(rating=18+) = %d, want 1", got)
	}
	if got := s.Facets["vis-b-all"]["rating"]["tag_rating_strict"]; got != 0 {
		t.Fatalf("facet(rating=18+) for group-b viewer = %d, want 0（不可见版本不计入分面）", got)
	}

	// 逐版本模式（grouped=false）：同组三版本各出一行，versionCount 恒为 1。
	nendoRows := rowsWithPrefix(s.Rows["ungrouped-all"], "mdl_nendo_")
	if len(nendoRows) != 3 {
		t.Fatalf("ungrouped-all: Nendoroid 出 %d 行, want 3（逐版本模式不收敛）", len(nendoRows))
	}
	for _, r := range nendoRows {
		if r[5] != "1" {
			t.Fatalf("ungrouped row %v: versionCount = %s, want 1（每行就是它自己）", r, r[5])
		}
		if r[1] != "nendoroid" {
			t.Fatalf("ungrouped row %v: groupKey = %s, want nendoroid（组归属不因模式而变）", r, r[1])
		}
	}
	// **种子的对立性质守卫**：逐版本行按 updated_at DESC 返回，所以"1.10 的 updated_at
	// 最旧"等价于"它在同组三行里排最后"。若将来改 seed 让它变成最新，上面那条
	// "代表版本由版本号决定"就失去鉴别力（会退化成"最新者当选"也能通过）。
	if nendoRows[2][0] != "mdl_nendo_v110" {
		t.Fatalf("seed 失去鉴别力：ungrouped 顺序 = %v，Nendoroid 1.10 必须是 updated_at 最旧的那一行",
			[]string{nendoRows[0][0], nendoRows[1][0], nendoRows[2][0]})
	}

	// 人工并入（group_locked=1）：空组键的自动重扫不得把它移出组。
	// 先确认种子是对立的：lock_v10 确实是组内成员（顶层只有代表 2.0 那一行）。
	lockedGroup := rowOf(t, s.Rows["all"], "mdl_lock_v20")
	assertFields(t, lockedGroup, map[int]string{
		1: "locked_set",
		3: "2.0",
		5: "2", // lock_v10(1.0) + lock_v20(2.0)
	})
	if rows := rowsWithPrefix(s.Rows["all"], "mdl_lock_v10"); len(rows) != 0 {
		t.Fatalf("all: 锁定成员不应各自成行，got %v", rows)
	}
	// 重扫之后：锁定的 1.0 仍在组里且仍带版本号；未锁定的 2.0 退成"自成一组"。
	afterLocked := rowOf(t, s.Rows["after-detach"], "mdl_lock_v10")
	assertFields(t, afterLocked, map[int]string{
		1: "locked_set", // 组归属没被抹掉
		3: "1.5",        // 重扫写入的新版本号，没被空组键抹掉
		5: "1",          // 组内只剩它自己
	})
	afterUnlocked := rowOf(t, s.Rows["after-detach"], "mdl_lock_v20")
	assertFields(t, afterUnlocked, map[int]string{
		1: "model:mdl_lock_v20", // 未锁定行照旧解除归属
		3: "",
		5: "1",
	})
	if s.GroupOps["detach-missing"] != "true" {
		t.Fatalf("空组键作用于不存在的模型应返回 ErrNotFound，got %q", s.GroupOps["detach-missing"])
	}
	// 锁定行被重扫到**新版本号**（组键不变）：只跟版本号，归属与组表都不动。
	// 组内成员数仍是 2（locked + 尚未解除的 lock_v20），且组表没有多出条目
	// （下面 len(s.Groups)==3 也守着这一点）。
	rescan := strings.Split(s.GroupOps["locked-rescan"], "|")
	if len(rescan) != 7 {
		t.Fatalf("locked-rescan = %q, want 7 fields", s.GroupOps["locked-rescan"])
	}
	if rescan[0] != "locked_set" || rescan[2] != "1.5" || rescan[3] != "1000500000000" {
		t.Fatalf("locked-rescan = %v, want locked_set / 1.5 / 1000500000000（锁定行仍跟版本号）", rescan)
	}
	if rescan[4] != "2" {
		t.Fatalf("locked-rescan versionCount = %s, want 2（组内 locked + lock_v20）", rescan[4])
	}

	// 版本列表：可见性过滤 + 版本号降序 + IsCurrent 只对传入的版本为真。
	versions := splitRows(s.Versions["nendo_v19"])
	if len(versions) != 3 {
		t.Fatalf("versions(nendo_v19) = %v, want 3", versions)
	}
	wantLabels := []string{"1.10", "1.9", "1.0"}
	for i, v := range versions {
		if v[1] != wantLabels[i] {
			t.Fatalf("versions[%d].label = %q, want %q（版本号降序）", i, v[1], wantLabels[i])
		}
		if wantCurrent := boolStr(v[0] == "mdl_nendo_v19"); v[3] != wantCurrent {
			t.Fatalf("versions[%d].isCurrent = %s, want %s", i, v[3], wantCurrent)
		}
	}
	// 目标版本不可见 → 空列表（不把同组其它可见版本列给看不见入口的主体）。
	if got := s.Versions["restrict_v30@vis-b"]; got != "" {
		t.Fatalf("versions(restrict_v30) for group-b viewer = %q, want empty", got)
	}

	// 详情：组字段与所属组同口径（notes 来自 seed 的备注）。
	detail := strings.Split(s.Details["nendo_v19"], "|")
	if len(detail) != 7 {
		t.Fatalf("detail(nendo_v19) = %q, want 7 fields", s.Details["nendo_v19"])
	}
	if detail[0] != "nendoroid" || detail[1] != "Nendoroid" || detail[2] != "1.9" {
		t.Fatalf("detail(nendo_v19) groupKey/groupTitle/label = %v", detail[:3])
	}
	if detail[4] != "3" {
		t.Fatalf("detail(nendo_v19).versionCount = %s, want 3", detail[4])
	}
	if detail[5] != "引擎要求：YSM mod ≥ 2.5" {
		t.Fatalf("detail(nendo_v19).notes = %q, want the seeded note", detail[5])
	}
	if detail[6] != "Nendoroid/3" {
		t.Fatalf("detail(nendo_v19).group = %q, want Nendoroid/3", detail[6])
	}
	if soloDetail := strings.Split(s.Details["solo"], "|"); soloDetail[0] != "model:mdl_solo" || soloDetail[6] != "-" {
		t.Fatalf("detail(solo) = %v, want model:mdl_solo and no group", soloDetail)
	}

	// 组仓储：List 与 Members 是管理端口径（全量成员、versionCount = 3）。
	if len(s.Groups) != 3 {
		t.Fatalf("groups = %v, want 3（nendoroid + restricted set + locked set）", s.Groups)
	}
	// 锁定行重扫时用的是**新组键**（fresh locked key）：任何后端若先 Ensure 再保 group_id，
	// 这里就会多出一个 0 成员的组（4 条而不是 3 条，且 memberCount 为 0）。
	for _, g := range s.Groups {
		if strings.HasSuffix(g, "|0") {
			t.Fatalf("自动分组给锁定模型留下了 0 成员的组：%v（全部组：%v）", g, s.Groups)
		}
	}
	if s.GroupOps["ensure-same-id"] != "true" {
		t.Fatalf("Ensure 不幂等：%+v", s.GroupOps)
	}
	if s.GroupOps["ensure-kept-title"] != "true" {
		t.Fatalf("重复 Ensure 覆盖了标题：%+v", s.GroupOps)
	}
	if want := "nendoroid|Nendoroid Renamed|true|3"; s.GroupOps["after-rename"] != want {
		t.Fatalf("after-rename = %q, want %q", s.GroupOps["after-rename"], want)
	}
	members := splitRows(s.GroupOps["members"])
	if len(members) != 3 {
		t.Fatalf("members = %v, want 3", members)
	}
	for i, want := range []string{"mdl_nendo_v110", "mdl_nendo_v19", "mdl_nendo_v10"} {
		if members[i][0] != want {
			t.Fatalf("members[%d] = %s, want %s（version_sort DESC）", i, members[i][0], want)
		}
		if members[i][5] != "3" {
			t.Fatalf("members[%d].versionCount = %s, want 3（管理端是全量成员数）", i, members[i][5])
		}
	}

	// 备注三态：set 写入、nil 不动、"" 清空、再覆盖。
	wantNotes := "set=ysms >= 2.0 > nil=ysms >= 2.0 > clear= > overwrite=ysms >= 3.0"
	if s.NotesOps["states"] != wantNotes {
		t.Fatalf("notes three states = %q, want %q", s.NotesOps["states"], wantNotes)
	}

	// 根级下载开关：新建根默认允许（DDL 默认 1），显式关闭生效，缺 ID → ErrNotFound。
	foundDefault := false
	for _, line := range s.Roots {
		if strings.HasPrefix(line, "root_1|") && strings.HasSuffix(line, "downloadEnabled=true") {
			foundDefault = true
		}
	}
	if !foundDefault {
		t.Fatalf("root_1 的 downloadEnabled 默认值不是 true：%v", s.Roots)
	}
	if !containsString(s.Roots, "after-set|downloadEnabled=false") || !containsString(s.Roots, "missing-root|ErrNotFound") {
		t.Fatalf("SetDownloadEnabled 语义不符：%v", s.Roots)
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

// suggestCaliber 是一次「联想 vs 分面」对账的全部原料。
type suggestCaliber struct {
	// Names 按「可见性/前缀 -> 返回顺序的 name#count」：顺序本身是语义（计数降序、name 升序）。
	Names map[string][]string
	// Counts 按「可见性/前缀 -> tagID -> 计数」。
	Counts map[string]map[string]int
	// Types 按「可见性/前缀 -> tagID -> 标签类型」，用于把联想的结果对到对应分面。
	Types map[string]map[string]domain.TagType
	// Facets 按「可见性 -> 分面类型 -> tagID -> 计数」（默认收敛模式，同一次检索）。
	Facets map[string]map[string]map[string]int
}

// TestSuggestSharesFacetCaliber 钉住「联想与分面同口径」（round 12 的裁决）在两个后端上的表现：
//
//   - 默认（收敛）模式：同一个标签，联想的计数与分面的计数**必须相等**；
//   - 只挂在非代表版本上的标签（种子里 tag_author_luka 挂在 restrict_v20，而组 a+b 的
//     主体看到的代表版本是 restrict_v30）按"组"计 1，而不是按版本计 2；
//   - 前缀归一（半角大写 / 全角 / 中文）在两个后端给出完全相同的联想。
//
// 为什么单列一个用例：equalSnapshots 只能证明"两边一样"，证明不了"两边都对"——这条
// 口径的病灶恰好是"两边一样、但都与分面不同"（复审 M3：联想按版本数、分面按组数）。
func TestSuggestSharesFacetCaliber(t *testing.T) {
	backends := openBackends(t)

	// 前缀：ASCII / 归一后等价的半角大写与全角大写 / 中文。
	// "MIKU" 与 "ＭＩＫＵ" 经 textnorm.Normalize 都是 "miku"，必须与 "mik" 同结果。
	prefixes := []string{"mik", "MIKU", "ＭＩＫＵ", "lu", "luka", "初"}

	run := func(t *testing.T, store app.Store) suggestCaliber {
		t.Helper()
		ctx := context.Background()
		s := seedAll(t, store)
		out := suggestCaliber{
			Names:  map[string][]string{},
			Counts: map[string]map[string]int{},
			Types:  map[string]map[string]domain.TagType{},
			Facets: map[string]map[string]map[string]int{},
		}
		views := map[string]domain.VisibilityFilter{
			"a+b": visFor(s, "a", "b"),
			"b":   visFor(s, "b"),
		}
		for view, vis := range views {
			// 分面：一次默认检索的五个分面（与联想同一份收敛可见集）。
			if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				res, err := tx.Models().SearchVisible(ctx, vis, domain.SearchSpec{Limit: 10})
				if err != nil {
					return err
				}
				facets := map[string]map[string]int{}
				for _, ft := range domain.FacetTypes {
					m := map[string]int{}
					for _, fc := range res.Facets.ForType(ft) {
						m[string(fc.TagID)] = fc.Count
					}
					facets[string(ft)] = m
				}
				out.Facets[view] = facets
				return nil
			}); err != nil {
				t.Fatalf("%s facets: %v", view, err)
			}
			for _, prefix := range prefixes {
				key := view + "/" + prefix
				counts := map[string]int{}
				types := map[string]domain.TagType{}
				if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
					sugs, err := tx.Models().SuggestVisible(ctx, vis, prefix, nil, 50)
					if err != nil {
						return err
					}
					for _, sg := range sugs {
						out.Names[key] = append(out.Names[key],
							fmt.Sprintf("%s#%d", sg.Name, sg.Count))
						counts[string(sg.TagID)] = sg.Count
						types[string(sg.TagID)] = sg.Type
					}
					return nil
				}); err != nil {
					t.Fatalf("%s suggest %q: %v", view, prefix, err)
				}
				out.Counts[key] = counts
				out.Types[key] = types
			}
		}
		return out
	}

	calibers := map[string]suggestCaliber{}
	for _, b := range backends {
		calibers[b.name] = run(t, b.store)
	}

	for _, name := range []string{"sqlite", "mariadb"} {
		c, ok := calibers[name]
		if !ok {
			t.Fatalf("缺少后端 %s 的结果", name)
		}

		// 1) 同口径：联想里出现的每个标签，计数必须与该次检索的分面计数**逐字相等**
		//    （两者数的都是"未收敛可见集里挂了该标签的不同组键数"，见 round 13 的裁决）。
		for key, counts := range c.Counts {
			view, prefix, ok := strings.Cut(key, "/")
			if !ok {
				t.Fatalf("bad key %q", key)
			}
			facets := c.Facets[view]
			for tagID, n := range counts {
				typ := string(c.Types[key][tagID])
				want := facets[typ][tagID]
				if n != want {
					t.Fatalf("%s: %s 前缀 %q 的标签 %s 联想计数 %d != 分面计数 %d（必须同口径）",
						name, view, prefix, tagID, n, want)
				}
			}
		}

		// 2) 非代表版本上的标签：计数是"用这个标签筛选会得到多少个组"，所以
		//    Luka（挂在 restrict 2.0，一个**非**代表版本上）在两个可见性下都是 2
		//    （mdl_luka 自己 + restricted_set 这一组），分面与联想逐字相等。
		//    旧口径（只数代表版本）在 a+b 下给 1、甚至 0（若该标签只挂在旧版本上），
		//    而点下去筛选能筛出对应的组数——那正是 round 13 要消除的矛盾。
		//    按**版本**计数会给 3（luka + restrict 1.0/2.0 上各一次）——那是另一种错值。
		if got := c.Counts["a+b/luka"]["tag_author_luka"]; got != 2 {
			t.Fatalf("%s: 组 a+b 的 luka 联想计数 = %d, want 2（按组计，不是按版本计 3）", name, got)
		}
		if got := c.Facets["a+b"]["author"]["tag_author_luka"]; got != 2 {
			t.Fatalf("%s: 组 a+b 的 luka 分面计数 = %d, want 2", name, got)
		}
		if got := c.Counts["b/luka"]["tag_author_luka"]; got != 2 {
			t.Fatalf("%s: 组 b 的 luka 联想计数 = %d, want 2（luka + restricted_set）", name, got)
		}

		// 3) 前缀归一：mik / MIKU / ＭＩＫＵ 三个写法必须给出同一份联想。
		for _, view := range []string{"a+b", "b"} {
			base := c.Counts[view+"/mik"]
			if len(base) == 0 {
				t.Fatalf("%s: %s 的 mik 联想为空", name, view)
			}
			if got := c.Counts[view+"/MIKU"]; !reflect.DeepEqual(got, base) {
				t.Fatalf("%s: %s 的 MIKU 联想 %v != mik 联想 %v", name, view, got, base)
			}
			if got := c.Counts[view+"/ＭＩＫＵ"]; !reflect.DeepEqual(got, base) {
				t.Fatalf("%s: %s 的全角 ＭＩＫＵ 联想 %v != mik 联想 %v（前缀必须走 textnorm.Normalize）",
					name, view, got, base)
			}
			// 中文前缀：canonical「初音未来」必须被「初」命中。
			if _, ok := c.Counts[view+"/初"]["tag_char_miku"]; !ok {
				t.Fatalf("%s: %s 的中文前缀「初」没有命中 tag_char_miku（%v）",
					name, view, c.Counts[view+"/初"])
			}
		}
	}

	// 4) 两个后端逐字段一致（名字、计数、顺序、分面）。
	if !reflect.DeepEqual(calibers["sqlite"], calibers["mariadb"]) {
		aj, _ := json.Marshal(calibers["sqlite"])
		bj, _ := json.Marshal(calibers["mariadb"])
		t.Fatalf("联想/分面口径不一致：\n sqlite  = %s\n mariadb = %s", aj, bj)
	}
}

// nonRepSnap 是「标签只挂在非代表版本上」这一场景在单个后端上的行为快照。
//
// 三样都来自**同一次** SearchVisible 调用簇：分面、联想、以及"用这个标签筛选之后"
// 的组数与行。三者必须讲同一个故事，否则就是本轮要修的那种自相矛盾。
type nonRepSnap struct {
	// Facets 是「类型 -> 标签ID -> 计数」。
	Facets map[string]map[string]int `json:"facets"`
	// Suggest 是「前缀 -> 标签ID -> 计数」。
	Suggest map[string]map[string]int `json:"suggest"`
	// FilteredTotals 是「标签ID -> 用该标签筛选后的组数（TotalEstimate）」。
	FilteredTotals map[string]int `json:"filteredTotals"`
	// FilteredRows 是「标签ID -> 筛选后按返回顺序串接的 modelRowString」。
	FilteredRows map[string]string `json:"filteredRows"`
}

// TestTagsOnNonRepresentativeParity 钉住 round 13 的计数口径在**两个后端上都成立**：
//
//	分面计数 == 联想计数 == 用该标签筛选后的组数（TotalEstimate）
//
// 数据集是专门为"标签只挂在非代表版本上"造的（场景名 tags-on-non-representative）：
//
//	组 Tagged Set：1.0 / 2.0 / 3.0（代表版本 3.0，除非 3.0 被 ACL 挡掉）
//	组 Other Set：1.0 / 2.0（代表版本 2.0）
//	未分组：solo_a / solo_b（各自成组）
//
//	oldonly  只挂 Tagged 1.0 / 2.0（两个都**不是**代表版本）⇒ 1 组
//	every    Tagged 三版本 + solo_b ⇒ 2 组（3 个版本只算 1 组）
//	legacy   Tagged 1.0 + Other 2.0 + solo_a ⇒ 3 组
//	secret   只挂 Tagged 3.0，且授权只给组 g-nr ⇒ 无该组的主体看不到它（0）
//
// 旧口径（round 12：只数代表版本）在 viewer 视角会给 oldonly = 0，而用 oldonly 筛选
// 能筛出 1 组——徽标说没有、点下去有结果。新口径下三处数字相同，两个后端也相同。
func TestTagsOnNonRepresentativeParity(t *testing.T) {
	backends := openBackends(t)

	const (
		tagOldOnly = domain.TagID("tag_nr_oldonly")
		tagEvery   = domain.TagID("tag_nr_every")
		tagLegacy  = domain.TagID("tag_nr_legacy")
		tagSecret  = domain.TagID("tag_nr_secret")
	)
	allTags := []domain.TagID{tagOldOnly, tagEvery, tagLegacy, tagSecret}

	run := func(t *testing.T, store app.Store) map[string]nonRepSnap {
		t.Helper()
		ctx := context.Background()
		base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "g_nr", Name: "g-nr", CreatedAt: base}); err != nil {
				return err
			}
			for _, tg := range []domain.Tag{
				{ID: tagOldOnly, Type: domain.TagCustom, Name: "Old Only", Canonical: "oldonly"},
				{ID: tagEvery, Type: domain.TagCustom, Name: "Every", Canonical: "every"},
				{ID: tagLegacy, Type: domain.TagCustom, Name: "Legacy", Canonical: "legacy"},
				{ID: tagSecret, Type: domain.TagCustom, Name: "Secret", Canonical: "secret"},
			} {
				if err := tx.Tags().Create(ctx, tg); err != nil {
					return err
				}
			}
			// secret 只授权给 g_nr：3.0 因此对无组主体不可见（可见性过滤在收敛之前）。
			if err := tx.Policies().Set(ctx, tagSecret, []domain.GroupID{"g_nr"}, base); err != nil {
				return err
			}
			if err := tx.Roots().Create(ctx, domain.Root{
				ID: "root_nr", Path: "/nonrep", Label: "nr", Enabled: true, CreatedAt: base,
			}); err != nil {
				return err
			}

			type seed struct {
				key     string
				name    string
				group   string
				label   string
				sort    int64
				tags    []domain.TagID
				sec     int
				grouped bool
			}
			seeds := []seed{
				{"tagged_v10", "Tagged Set 1.0", "tagged_set", "1.0", 1_000_000, []domain.TagID{tagOldOnly, tagEvery, tagLegacy}, 1, true},
				{"tagged_v20", "Tagged Set 2.0", "tagged_set", "2.0", 2_000_000, []domain.TagID{tagOldOnly, tagEvery}, 2, true},
				{"tagged_v30", "Tagged Set 3.0", "tagged_set", "3.0", 3_000_000, []domain.TagID{tagEvery, tagSecret}, 3, true},
				{"other_v10", "Other Set 1.0", "other_set", "1.0", 1_000_000, nil, 4, true},
				{"other_v20", "Other Set 2.0", "other_set", "2.0", 2_000_000, []domain.TagID{tagLegacy}, 5, true},
				// 两个未分组模型：各自成组（groupKey = model:<id>）。
				{"solo_a", "Solo A", "", "", 0, []domain.TagID{tagLegacy}, 6, false},
				{"solo_b", "Solo B", "", "", 0, []domain.TagID{tagEvery}, 7, false},
			}
			for _, s := range seeds {
				at := at(s.sec)
				srcID := domain.SourceID("src_nr_" + s.key)
				if _, err := tx.Sources().Upsert(ctx, domain.Source{
					ID: srcID, RootID: "root_nr", RelPath: s.key, FileKind: domain.FileDir,
					Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
					ContentDigest: "digest-nr-" + s.key, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				modelID := domain.ModelID("mdl_nr_" + s.key)
				if _, err := tx.Models().Create(ctx, domain.Model{
					ID: modelID, SourceID: srcID, DisplayName: s.name,
					SearchKey: search.SearchKey(s.name), State: domain.ModelPendingReview,
					RowVersion: 1, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				if len(s.tags) > 0 {
					if _, err := tx.Models().PatchMetadata(ctx, modelID, 1,
						domain.MetadataPatch{AddTags: s.tags}, at); err != nil {
						return err
					}
				}
				revID := domain.RevisionID("rev_nr_" + s.key)
				if err := tx.Revisions().Create(ctx, domain.ModelRevision{
					RevisionSummary: domain.RevisionSummary{
						ID: revID, ModelID: modelID, Generation: 1,
						Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
						CreatedAt:  at,
					},
					InputDigest: "digest-nr-" + s.key,
				}); err != nil {
					return err
				}
				if err := tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, at); err != nil {
					return err
				}
				if s.grouped {
					// 组归属走 ingest 的同一条路径（组键/标题/版本号/版本键）。
					if err := tx.Models().AssignGroup(ctx, modelID, s.group, "Tagged Set", s.label, s.sort, at); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("tags-on-non-representative seed: %v", err)
		}

		views := map[string]domain.VisibilityFilter{
			// 无组主体：带 secret 的 3.0 不可见 ⇒ Tagged 的代表版本下移到 2.0。
			"viewer": {UserID: "u-nr", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1},
			// g_nr 主体：3.0 可见 ⇒ 代表版本 3.0、secret 进入分面。
			"privileged": {UserID: "u-nr2", Role: domain.RoleViewer, GroupIDs: []domain.GroupID{"g_nr"}, PolicyEpoch: 1, CatalogEpoch: 1},
		}

		collect := func(vis domain.VisibilityFilter, spec domain.SearchSpec) (map[string]map[string]int, []string, int) {
			t.Helper()
			var (
				rows   []string
				facets map[string]map[string]int
				total  int
			)
			if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				res, err := tx.Models().SearchVisible(ctx, vis, spec)
				if err != nil {
					return err
				}
				for _, it := range res.Items {
					rows = append(rows, modelRowString(it))
				}
				facets = map[string]map[string]int{}
				for _, ft := range domain.FacetTypes {
					m := map[string]int{}
					for _, fc := range res.Facets.ForType(ft) {
						m[string(fc.TagID)] = fc.Count
					}
					facets[string(ft)] = m
				}
				total = res.TotalEstimate
				return nil
			}); err != nil {
				t.Fatalf("non-representative search: %v", err)
			}
			return facets, rows, total
		}

		out := map[string]nonRepSnap{}
		for view, vis := range views {
			facets, _, _ := collect(vis, domain.SearchSpec{Limit: 10})
			snap := nonRepSnap{
				Facets:         facets,
				Suggest:        map[string]map[string]int{},
				FilteredTotals: map[string]int{},
				FilteredRows:   map[string]string{},
			}
			// 联想：前缀按 canonical 前几位取，保证每个标签都能被单独观察到。
			for prefix, tag := range map[string]domain.TagID{
				"old": tagOldOnly, "eve": tagEvery, "leg": tagLegacy, "sec": tagSecret,
			} {
				counts := map[string]int{}
				if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
					sugs, err := tx.Models().SuggestVisible(ctx, vis, prefix, nil, 50)
					if err != nil {
						return err
					}
					for _, sg := range sugs {
						if sg.TagID == tag {
							counts[string(sg.TagID)] = sg.Count
						}
					}
					return nil
				}); err != nil {
					t.Fatalf("non-representative suggest %q: %v", prefix, err)
				}
				snap.Suggest[prefix] = counts
			}
			// 逐个标签筛选：组数必须与分面徽标相等（这是本轮统一的那个等式）。
			for _, tag := range allTags {
				_, rows, total := collect(vis, domain.SearchSpec{
					Filters: domain.Filters{Custom: []domain.TagID{tag}},
					Limit:   10,
				})
				snap.FilteredTotals[string(tag)] = total
				snap.FilteredRows[string(tag)] = strings.Join(rows, " > ")
			}
			out[view] = snap
		}
		return out
	}

	snaps := map[string]map[string]nonRepSnap{}
	for _, b := range backends {
		snaps[b.name] = run(t, b.store)
	}

	// 1) 两个后端逐字段一致（分面、联想、筛选后的组数与行）。
	if !reflect.DeepEqual(snaps["sqlite"], snaps["mariadb"]) {
		aj, _ := json.Marshal(snaps["sqlite"])
		bj, _ := json.Marshal(snaps["mariadb"])
		t.Fatalf("tags-on-non-representative 上 sqlite 与 mariadb 不一致：\n sqlite  = %s\n mariadb = %s", aj, bj)
	}

	// 2) 口径等式逐条成立：分面计数 == 联想计数 == 筛选后的组数。
	for _, name := range []string{"sqlite", "mariadb"} {
		for view, snap := range snaps[name] {
			for _, tag := range allTags {
				facet := snap.Facets[string(domain.TagCustom)][string(tag)]
				total := snap.FilteredTotals[string(tag)]
				if facet != total {
					t.Fatalf("%s/%s: 标签 %s 的分面计数 %d != 筛选后的组数 %d（必须相等）",
						name, view, tag, facet, total)
				}
				// 每个标签都能用自己的前缀联想出来；计数必须与分面相等。
				prefix := map[domain.TagID]string{
					tagOldOnly: "old", tagEvery: "eve", tagLegacy: "leg", tagSecret: "sec",
				}[tag]
				got, ok := snap.Suggest[prefix][string(tag)]
				if facet == 0 {
					if ok {
						t.Fatalf("%s/%s: 标签 %s 分面为 0，联想却给出 %d（同一个 0 必须两边都是 0）",
							name, view, tag, got)
					}
					continue
				}
				if !ok || got != facet {
					t.Fatalf("%s/%s: 标签 %s 的联想计数 %d(存在=%t) != 分面计数 %d",
						name, view, tag, got, ok, facet)
				}
			}
		}
	}

	// 3) 与实现无关的期望值：这是"旧版本上的标签"重新可见的证据。
	viewer := snaps["sqlite"]["viewer"]
	if got := viewer.Facets["custom"]["tag_nr_oldonly"]; got != 1 {
		t.Fatalf("viewer: oldonly 分面 = %d, want 1（只挂非代表版本的标签必须出现在分面里）", got)
	}
	if got := viewer.Suggest["old"]["tag_nr_oldonly"]; got != 1 {
		t.Fatalf("viewer: oldonly 联想 = %d, want 1（旧版本上的标签必须可被联想发现）", got)
	}
	// 用 oldonly 筛选：1 个组，代表版本是命中集合里的 2.0（全局代表 3.0 没这个标签）。
	oldRows := splitRows(viewer.FilteredRows["tag_nr_oldonly"])
	if len(oldRows) != 1 {
		t.Fatalf("viewer: 按 oldonly 筛选出 %d 行, want 1（%v）", len(oldRows), oldRows)
	}
	if row := oldRows[0]; row[0] != "mdl_nr_tagged_v20" || row[3] != "2.0" || row[5] != "2" {
		t.Fatalf("viewer: 按 oldonly 筛选的代表版本 = %v, want mdl_nr_tagged_v20/2.0/versionCount 2", row)
	}
	// every 挂在同组三个版本上：按组 2（Tagged Set + solo_b），按版本会是 4。
	if got := viewer.Facets["custom"]["tag_nr_every"]; got != 2 {
		t.Fatalf("viewer: every 分面 = %d, want 2（同组三版本算 1 组）", got)
	}
	if got := viewer.Facets["custom"]["tag_nr_legacy"]; got != 3 {
		t.Fatalf("viewer: legacy 分面 = %d, want 3（Tagged/Other/solo_a 各 1 组）", got)
	}
	// 可见性先于计数：secret 挂在 3.0 上，无组主体看不到 3.0 ⇒ 分面 0、筛选 0 组。
	if got := viewer.Facets["custom"]["tag_nr_secret"]; got != 0 {
		t.Fatalf("viewer: secret 分面 = %d, want 0（不可见版本上的标签不进分面）", got)
	}
	if got := viewer.FilteredTotals["tag_nr_secret"]; got != 0 {
		t.Fatalf("viewer: 按 secret 筛选 = %d 组, want 0", got)
	}

	// 4) 有权限的主体：3.0 可见 ⇒ secret = 1，代表版本回到 3.0，Tagged 的版本数是 3。
	privileged := snaps["sqlite"]["privileged"]
	if got := privileged.Facets["custom"]["tag_nr_secret"]; got != 1 {
		t.Fatalf("privileged: secret 分面 = %d, want 1", got)
	}
	if got := privileged.FilteredTotals["tag_nr_secret"]; got != 1 {
		t.Fatalf("privileged: 按 secret 筛选 = %d 组, want 1", got)
	}
	allRows := splitRows(privileged.FilteredRows["tag_nr_every"])
	if len(allRows) != 2 {
		t.Fatalf("privileged: 按 every 筛选出 %d 行, want 2（Tagged Set + solo_b；%v）", len(allRows), allRows)
	}
	// 行序是 updated_at DESC（solo_b 最新），所以按 id 找那一行再断言字段。
	var taggedRow []string
	for _, row := range allRows {
		if row[0] == "mdl_nr_tagged_v30" {
			taggedRow = row
		}
	}
	if taggedRow == nil || taggedRow[3] != "3.0" || taggedRow[5] != "3" {
		t.Fatalf("privileged: Tagged Set 那一行 = %v, want versionLabel 3.0 / versionCount 3（三版本全可见）", taggedRow)
	}
}

// noGroupSnap 是「库里没有任何组」这一场景的行为快照。
type noGroupSnap struct {
	// Default / Ungrouped 是按返回顺序串接的 modelRowString（见 modelRowString）。
	Default   string
	Ungrouped string
	Facets    map[string]map[string]int
	Total     int
}

// TestNoGroupCatalogParity 钉住「库里没有任何版本组时」两个后端的行为。
//
// 为什么单列一个用例：检索入口在"全库没有组"时会跳过收敛（T11 的性能裁决，见
// internal/persistence/sqlite/search.go 的 hasAnyGroup）。无组时收敛是恒等变换
// ——每行自成一组、versionCount 恒 1、组键都是 model:<id>——但"恒等"必须由测试证明：
// 少算/多算收敛字段、分面口径变化、两个后端谁只改了一半，都会在这里红。
//
// 现有（有组的）seed 覆盖的是收敛路径本身；这里用一份**全新、无组**的数据集，
// 因此不受 runScenario 的种子影响。
func TestNoGroupCatalogParity(t *testing.T) {
	backends := openBackends(t)

	run := func(t *testing.T, store app.Store) noGroupSnap {
		t.Helper()
		ctx := context.Background()
		base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

		// 种子：3 个已发布模型、互不分组；两个 author 标签让分面有内容。
		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			if err := tx.Roots().Create(ctx, domain.Root{
				ID: "root_ng", Path: "/nogroup", Label: "ng", Enabled: true, CreatedAt: base,
			}); err != nil {
				return err
			}
			for _, tg := range []domain.Tag{
				{ID: "tag_ng_a", Type: domain.TagAuthor, Name: "Alpha", Canonical: "alpha"},
				{ID: "tag_ng_b", Type: domain.TagAuthor, Name: "Beta", Canonical: "beta"},
			} {
				if err := tx.Tags().Create(ctx, tg); err != nil {
					return err
				}
			}
			seeds := []struct {
				key   string
				name  string
				tags  []domain.TagID
				stamp int
			}{
				{"alpha", "Alpha Model", []domain.TagID{"tag_ng_a"}, 0},
				{"beta", "Beta Model", []domain.TagID{"tag_ng_a"}, 1},
				{"gamma", "Gamma Model", []domain.TagID{"tag_ng_b"}, 2},
			}
			for _, s := range seeds {
				at := base.Add(time.Duration(s.stamp) * time.Second)
				srcID := domain.SourceID("src_ng_" + s.key)
				if _, err := tx.Sources().Upsert(ctx, domain.Source{
					ID: srcID, RootID: "root_ng", RelPath: s.key, FileKind: domain.FileDir,
					Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
					ContentDigest: "digest-ng-" + s.key, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				modelID := domain.ModelID("mdl_ng_" + s.key)
				if _, err := tx.Models().Create(ctx, domain.Model{
					ID: modelID, SourceID: srcID, DisplayName: s.name,
					SearchKey: search.SearchKey(s.name), State: domain.ModelPendingReview,
					RowVersion: 1, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				if _, err := tx.Models().PatchMetadata(ctx, modelID, 1,
					domain.MetadataPatch{AddTags: s.tags}, at); err != nil {
					return err
				}
				revID := domain.RevisionID("rev_ng_" + s.key)
				if err := tx.Revisions().Create(ctx, domain.ModelRevision{
					RevisionSummary: domain.RevisionSummary{
						ID: revID, ModelID: modelID, Generation: 1,
						Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
						CreatedAt:  at,
					},
					InputDigest: "digest-ng-" + s.key,
				}); err != nil {
					return err
				}
				if err := tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, at); err != nil {
					return err
				}
				// 有意**不**调 AssignGroup：整个库没有任何组。
			}
			return nil
		}); err != nil {
			t.Fatalf("no-group seed: %v", err)
		}

		vis := domain.VisibilityFilter{UserID: "u-ng", Role: domain.RoleViewer, PolicyEpoch: 1, CatalogEpoch: 1}
		collect := func(spec domain.SearchSpec) (string, map[string]map[string]int, int) {
			t.Helper()
			var (
				rows   []string
				facets map[string]map[string]int
				total  int
			)
			if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				res, err := tx.Models().SearchVisible(ctx, vis, spec)
				if err != nil {
					return err
				}
				for _, it := range res.Items {
					rows = append(rows, modelRowString(it))
				}
				facets = map[string]map[string]int{}
				for _, ft := range domain.FacetTypes {
					m := map[string]int{}
					for _, fc := range res.Facets.ForType(ft) {
						m[string(fc.TagID)] = fc.Count
					}
					facets[string(ft)] = m
				}
				total = res.TotalEstimate
				return nil
			}); err != nil {
				t.Fatalf("no-group search: %v", err)
			}
			return strings.Join(rows, " > "), facets, total
		}

		defRows, defFacets, defTotal := collect(domain.SearchSpec{Limit: 10})
		ungRows, _, _ := collect(domain.SearchSpec{Limit: 10, Ungrouped: true})
		return noGroupSnap{Default: defRows, Ungrouped: ungRows, Facets: defFacets, Total: defTotal}
	}

	snaps := map[string]noGroupSnap{}
	for _, b := range backends {
		snaps[b.name] = run(t, b.store)
	}

	// 1) 无组库上，默认模式必须与逐版本模式逐字段相同（含 versionCount=1）。
	sqliteSnap := snaps["sqlite"]
	if sqliteSnap.Default == "" {
		t.Fatal("no-group catalog returned no rows")
	}
	if sqliteSnap.Default != sqliteSnap.Ungrouped {
		t.Fatalf("默认（收敛）与逐版本在无组库上不一致：\n default   = %s\n ungrouped = %s",
			sqliteSnap.Default, sqliteSnap.Ungrouped)
	}
	for _, row := range splitRows(sqliteSnap.Default) {
		if row[1] != "model:"+row[0] {
			t.Fatalf("row %v: groupKey 应为 model:<id>（全库无组）", row)
		}
		if row[5] != "1" {
			t.Fatalf("row %v: versionCount = %s, want 1（每行自成一组）", row, row[5])
		}
	}

	// 2) 两个后端在无组库上的默认结果必须一致。
	if !reflect.DeepEqual(snaps["sqlite"], snaps["mariadb"]) {
		aj, _ := json.Marshal(snaps["sqlite"])
		bj, _ := json.Marshal(snaps["mariadb"])
		t.Fatalf("无组库上 sqlite 与 mariadb 不一致：\n sqlite  = %s\n mariadb = %s", aj, bj)
	}
}

// groupListSnap 是"空组不可见"这一口径在单个后端上的行为快照。
type groupListSnap struct {
	// ListKeys 是 List 返回的组键（排序后）：0 成员组不得出现。
	ListKeys []string `json:"listKeys"`
	// EmptyGet 是 Get(空组) 的结果：行仍在库里（本版没有删除组的命令）。
	EmptyGet string `json:"emptyGet"`
	// AfterDrain / KeepGet 是"把有成员的组也拆空"之后的结果。
	AfterDrain []string `json:"afterDrain"`
	KeepGet    string   `json:"keepGet"`
}

// TestGroupListHidesEmptyGroupsParity 钉住两端一致的"空组不可见、行仍在库"口径。
//
// 为什么单独一条而不是塞进 TestBackendsBehaveIdentically：那条的快照是"同一批数据一路
// 操作下来的累积视图"，中途把组表清空会污染后续断言；这里用自包含的小数据把三条性质
// 单独钉死——拆分到空 → List 不返回、Get 仍可取到（行未删）、有成员的组仍在列表里。
func TestGroupListHidesEmptyGroupsParity(t *testing.T) {
	backends := openBackends(t)

	run := func(t *testing.T, store app.Store) groupListSnap {
		t.Helper()
		ctx := context.Background()
		base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)

		const (
			keepKey  = "keep group"
			emptyKey = "empty group"
		)
		var keepID, emptyID domain.ModelGroupID
		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			if err := tx.Roots().Create(ctx, domain.Root{
				ID: "root_eg", Path: "/emptygroups", Label: "eg", Enabled: true, CreatedAt: base,
			}); err != nil {
				return err
			}
			keep, err := tx.Groups().Ensure(ctx, keepKey, "Keep", base)
			if err != nil {
				return err
			}
			keepID = keep.ID
			empty, err := tx.Groups().Ensure(ctx, emptyKey, "Empty", base)
			if err != nil {
				return err
			}
			emptyID = empty.ID

			// 两个成员进 keep 组（run 一次即可，第二次重复 AssignGroup 是幂等的）。
			for i, key := range []string{"m1", "m2"} {
				at := base.Add(time.Duration(i) * time.Second)
				srcID := domain.SourceID("src_eg_" + key)
				if _, err := tx.Sources().Upsert(ctx, domain.Source{
					ID: srcID, RootID: "root_eg", RelPath: key, FileKind: domain.FileDir,
					Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
					ContentDigest: "digest-eg-" + key, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				modelID := domain.ModelID("mdl_eg_" + key)
				if _, err := tx.Models().Create(ctx, domain.Model{
					ID: modelID, SourceID: srcID, DisplayName: "Keep " + key,
					SearchKey: search.SearchKey("Keep " + key), State: domain.ModelPublished,
					RowVersion: 1, CreatedAt: at, UpdatedAt: at,
				}); err != nil {
					return err
				}
				if err := tx.Models().AssignGroup(ctx, modelID, keepKey, "Keep", key, int64(i+1)*1_000_000_000_000, at); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("empty-group seed: %v", err)
		}

		listKeys := func() []string {
			t.Helper()
			var keys []string
			if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				groups, err := tx.Groups().List(ctx)
				if err != nil {
					return err
				}
				for _, g := range groups {
					keys = append(keys, g.GroupKey)
				}
				return nil
			}); err != nil {
				t.Fatalf("List: %v", err)
			}
			sort.Strings(keys)
			return keys
		}
		get := func(id domain.ModelGroupID) string {
			t.Helper()
			var out string
			if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
				g, err := tx.Groups().Get(ctx, id)
				if err != nil {
					return err
				}
				out = fmt.Sprintf("%s|%d", g.Title, g.MemberCount)
				return nil
			}); err != nil {
				t.Fatalf("Get(%s): %v", id, err)
			}
			return out
		}

		snap := groupListSnap{}
		snap.ListKeys = listKeys()
		snap.EmptyGet = get(emptyID)

		// 把 keep 组的两个成员全部解除归属（= 全部拆走）。
		if err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			for _, key := range []string{"m1", "m2"} {
				if err := tx.Models().AssignGroup(ctx, domain.ModelID("mdl_eg_"+key), "", "", "", 0, base.Add(time.Hour)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("detach members: %v", err)
		}
		snap.AfterDrain = listKeys()
		// 两个组现在都是 0 成员：List 空，但 Get 都还能取到（行未删）。
		if got := get(emptyID); got != snap.EmptyGet {
			t.Fatalf("Get(empty) 在拆空前后不一致：before %q after %q", snap.EmptyGet, got)
		}
		snap.KeepGet = get(keepID)
		return snap
	}

	snaps := map[string]groupListSnap{}
	for _, b := range backends {
		snaps[b.name] = run(t, b.store)
	}

	// 1) 口径本身（用 sqlite 侧快照断言，两后端再由第 2 步对齐）。
	sqliteSnap := snaps["sqlite"]
	if want := []string{"keep group"}; !reflect.DeepEqual(sqliteSnap.ListKeys, want) {
		t.Fatalf("List 组键 = %v, want %v（0 成员组不得出现，有成员的组必须在）", sqliteSnap.ListKeys, want)
	}
	if sqliteSnap.EmptyGet != "Empty|0" {
		t.Fatalf("Get(空组) = %q, want \"Empty|0\"（行仍在库里）", sqliteSnap.EmptyGet)
	}
	if len(sqliteSnap.AfterDrain) != 0 {
		t.Fatalf("全部拆空后 List = %v, want 空", sqliteSnap.AfterDrain)
	}
	if sqliteSnap.KeepGet != "Keep|0" {
		t.Fatalf("Get(拆空的组) = %q, want \"Keep|0\"（行未删）", sqliteSnap.KeepGet)
	}

	// 2) 两后端必须一致。
	if !reflect.DeepEqual(snaps["sqlite"], snaps["mariadb"]) {
		aj, _ := json.Marshal(snaps["sqlite"])
		bj, _ := json.Marshal(snaps["mariadb"])
		t.Fatalf("空组可见性两端不一致：\n sqlite  = %s\n mariadb = %s", aj, bj)
	}
}

// ---- 组标签索引（model_group_tags）的 parity ----------------------------

// TestGroupTagIndexParity 钉住「组级标签索引」这个**内部派生表**在两个后端上逐条相同，
// 并且各自等于由 model_tags 现算的组标签集（防漂移）。
//
// 为什么 parity 要管一张内部表：分组/标签的每条写路径（PatchMetadata、AssignGroup、
// AssignMembers、Tags.Merge/Delete）都会重算它；两套适配器各自实现一遍这两条 SQL，
// "结果一致"不能靠读代码相信——一旦某一边的组键表达式或并集语义写错，表现只是
// 分面数字不同，而且只在某些数据形状下出现。索引是分面/联想的唯一输入，所以它就是
// 两个后端"分面为什么相等"的物证。
//
// 同时断言"索引 == 现算集合"：这是防漂移的核心不变量（写路径漏维护会在这里红）。
func TestGroupTagIndexParity(t *testing.T) {
	backends := openBackends(t)
	if len(backends) != 2 {
		t.Fatalf("expected sqlite and mariadb backends, got %d", len(backends))
	}
	snaps := map[string][]string{}
	derived := map[string][]string{}
	for _, b := range backends {
		// 同一批操作：seedAll + 场景里的分组/加删标签/拆分并入/标签合并删除。
		runScenario(t, b.store)
		snaps[b.name] = groupTagSnapshot(t, b.raw)
		derived[b.name] = derivedGroupTagSnapshot(t, b.raw, b.name)
	}

	// 防止空转：场景必须真的造出组标签（否则"两边都空"会假通过）。
	if len(snaps["sqlite"]) == 0 {
		t.Fatal("model_group_tags 快照为空：场景没有造出任何组标签，断言会空转")
	}
	if !reflect.DeepEqual(snaps["sqlite"], snaps["mariadb"]) {
		t.Fatalf("两后端的 model_group_tags 快照不等：\n sqlite  = %v\n mariadb = %v",
			snaps["sqlite"], snaps["mariadb"])
	}
	for _, b := range backends {
		if !reflect.DeepEqual(snaps[b.name], derived[b.name]) {
			t.Fatalf("%s: model_group_tags 与现算集合不等（写路径漏维护？）：\n index   = %v\n derived = %v",
				b.name, snaps[b.name], derived[b.name])
		}
	}
	// 两种键都必须出现：有组（group_id）与未分组（model:<id>）——同一张表覆盖两种收敛键
	// 是这张索引的设计前提（group_key 而不是 group_id）。
	var hasGroupKey, hasModelKey bool
	for _, row := range snaps["sqlite"] {
		key, _, _ := strings.Cut(row, "\x00")
		if strings.HasPrefix(key, "model:") {
			hasModelKey = true
		} else {
			hasGroupKey = true
		}
	}
	if !hasGroupKey || !hasModelKey {
		t.Fatalf("索引快照没有同时覆盖有组与未分组两种键（hasGroupKey=%t hasModelKey=%t）：%v",
			hasGroupKey, hasModelKey, snaps["sqlite"])
	}
}

// groupTagSnapshot 读出 model_group_tags 的全部 (组键, 标签) 对（按组键、标签排序）。
func groupTagSnapshot(t *testing.T, raw *sql.DB) []string {
	t.Helper()
	rows, err := raw.Query(`SELECT group_key, tag_id FROM model_group_tags ORDER BY group_key ASC, tag_id ASC`)
	if err != nil {
		t.Fatalf("read model_group_tags: %v", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var key, tag string
		if err := rows.Scan(&key, &tag); err != nil {
			t.Fatalf("scan model_group_tags: %v", err)
		}
		out = append(out, key+"\x00"+tag)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate model_group_tags: %v", err)
	}
	return out
}

// derivedGroupTagSnapshot 由 model_tags 现算「每组应有的标签集」。
//
// 组键表达式在测试里**按方言各写一份**（这是 parity 的本意：独立于实现的第二份文本）：
// MariaDB 用 CONCAT('model:', id)，SQLite 用 'model:' || id。
func derivedGroupTagSnapshot(t *testing.T, raw *sql.DB, backend string) []string {
	t.Helper()
	var query string
	switch backend {
	case "sqlite":
		query = `SELECT DISTINCT COALESCE(m.group_id, 'model:' || m.id), mt.tag_id
		           FROM model_tags mt JOIN models m ON m.id = mt.model_id
		          ORDER BY 1 ASC, 2 ASC`
	case "mariadb":
		query = `SELECT DISTINCT COALESCE(m.group_id, CONCAT('model:', m.id)), mt.tag_id
		           FROM model_tags mt JOIN models m ON m.id = mt.model_id
		          ORDER BY 1 ASC, 2 ASC`
	default:
		t.Fatalf("unknown backend %q", backend)
	}
	rows, err := raw.Query(query)
	if err != nil {
		t.Fatalf("%s: derive group tags: %v", backend, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var key, tag string
		if err := rows.Scan(&key, &tag); err != nil {
			t.Fatalf("%s: scan derived group tags: %v", backend, err)
		}
		out = append(out, key+"\x00"+tag)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: iterate derived group tags: %v", backend, err)
	}
	return out
}
