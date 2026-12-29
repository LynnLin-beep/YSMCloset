package mariadb

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// testNow 是固定时钟，避免测试依赖真实时间。
var testNow = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

// withTx 是测试里最常用的入口。
func withTx(t *testing.T, db *DB, fn func(ctx context.Context, tx app.Tx) error) error {
	t.Helper()
	return db.WithTx(context.Background(), fn)
}

// normalizeKey 与生产一致：唯一归一是 internal/textnorm。
func normalizeKey(s string) string { return textnorm.Normalize(s) }

func minutes(n int) time.Duration { return time.Duration(n) * time.Minute }

// fixture 是一套可见性测试数据：两个受限标签分别授权给组 A / 组 B，
// 第三个受限标签允许集为空（任何人都不可读）。设计稿 §10 的权限矩阵即基于此形状。
type fixture struct {
	db     *DB
	groupA domain.GroupID
	groupB domain.GroupID

	tagA    domain.TagID // 受限：仅组 A
	tagB    domain.TagID // 受限：仅组 B
	tagC    domain.TagID // 受限：允许集为空
	tagFree domain.TagID

	authorX domain.TagID
	authorY domain.TagID
	work1   domain.TagID
	work2   domain.TagID

	modelNone     domain.ModelID // 无受限标签，已发布
	modelA        domain.ModelID // tagA
	modelB        domain.ModelID // tagB
	modelAB       domain.ModelID // tagA + tagB
	modelC        domain.ModelID // tagC（空允许集）
	modelPending  domain.ModelID // 待审，任何主体都不可见
	modelInactive domain.ModelID // tagA，但来源 missing
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		db:            openTestDB(t),
		groupA:        "group-a",
		groupB:        "group-b",
		tagA:          "tag-restricted-a",
		tagB:          "tag-restricted-b",
		tagC:          "tag-restricted-empty",
		tagFree:       "tag-free",
		authorX:       "tag-author-x",
		authorY:       "tag-author-y",
		work1:         "tag-work-1",
		work2:         "tag-work-2",
		modelNone:     "model-none",
		modelA:        "model-a",
		modelB:        "model-b",
		modelAB:       "model-ab",
		modelC:        "model-c",
		modelPending:  "model-pending",
		modelInactive: "model-inactive",
	}

	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		for _, g := range []domain.GroupID{f.groupA, f.groupB} {
			if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: g, Name: string(g), CreatedAt: testNow}); err != nil {
				return err
			}
		}
		tags := []domain.Tag{
			{ID: f.tagA, Type: domain.TagCustom, Name: "Restricted A", Canonical: "restricted a"},
			{ID: f.tagB, Type: domain.TagCustom, Name: "Restricted B", Canonical: "restricted b"},
			{ID: f.tagC, Type: domain.TagCustom, Name: "Restricted Empty", Canonical: "restricted empty"},
			{ID: f.tagFree, Type: domain.TagCustom, Name: "Free", Canonical: "free"},
			{ID: f.authorX, Type: domain.TagAuthor, Name: "X", Canonical: "x"},
			{ID: f.authorY, Type: domain.TagAuthor, Name: "Y", Canonical: "y"},
			{ID: f.work1, Type: domain.TagWork, Name: "W1", Canonical: "w1"},
			{ID: f.work2, Type: domain.TagWork, Name: "W2", Canonical: "w2"},
		}
		for _, tg := range tags {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Policies().Set(ctx, f.tagA, []domain.GroupID{f.groupA}, testNow); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, f.tagB, []domain.GroupID{f.groupB}, testNow); err != nil {
			return err
		}
		// 空允许集：任何人都不可读（设计稿 §4.1）。
		if err := tx.Policies().Set(ctx, f.tagC, nil, testNow); err != nil {
			return err
		}

		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", Label: "library", Enabled: true, CreatedAt: testNow}); err != nil {
			return err
		}

		type modelSpec struct {
			id     domain.ModelID
			name   string
			state  domain.ModelState
			status domain.SourceStatus
			tags   []domain.TagID
		}
		specs := []modelSpec{
			{id: f.modelNone, name: "Miku Hatsune", state: domain.ModelPublished, status: domain.SourceActive, tags: []domain.TagID{f.authorX, f.work1}},
			{id: f.modelA, name: "Kitsune A", state: domain.ModelPublished, status: domain.SourceActive, tags: []domain.TagID{f.tagA, f.authorX, f.work2}},
			{id: f.modelB, name: "Kitsune B", state: domain.ModelPublished, status: domain.SourceActive, tags: []domain.TagID{f.tagB, f.authorY, f.work1}},
			{id: f.modelAB, name: "Kitsune AB", state: domain.ModelPublished, status: domain.SourceActive, tags: []domain.TagID{f.tagA, f.tagB, f.authorX, f.work1}},
			{id: f.modelC, name: "Hidden C", state: domain.ModelPublished, status: domain.SourceActive, tags: []domain.TagID{f.tagC}},
			{id: f.modelPending, name: "Pending P", state: domain.ModelPendingReview, status: domain.SourceActive, tags: []domain.TagID{f.authorY}},
			{id: f.modelInactive, name: "Gone G", state: domain.ModelPublished, status: domain.SourceMissing, tags: []domain.TagID{f.tagA}},
		}
		for i, s := range specs {
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(s.id)), RootID: "root",
				RelPath: string(s.id), FileKind: domain.FileDir,
				Status: s.status, Generation: 1, ScanGeneration: 1,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			if src.Status != s.status {
				if err := tx.Sources().SetStatus(ctx, src.ID, s.status, testNow); err != nil {
					return err
				}
			}
			created, err := tx.Models().Create(ctx, domain.Model{
				ID: s.id, SourceID: src.ID, DisplayName: s.name,
				SearchKey: normalizeKey(s.name), State: s.state,
				CreatedAt: testNow.Add(time.Duration(i) * time.Minute),
				UpdatedAt: testNow.Add(time.Duration(i) * time.Minute),
			})
			if err != nil {
				return err
			}
			if !created {
				t.Fatalf("model %s not created", s.id)
			}
			if len(s.tags) > 0 {
				if _, err := tx.Models().PatchMetadata(ctx, s.id, 1, domain.MetadataPatch{AddTags: s.tags}, testNow); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fixture setup: %v", err)
	}
	return f
}

func (f *fixture) vis(groups ...domain.GroupID) domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       "user-viewer",
		Role:         domain.RoleViewer,
		GroupIDs:     groups,
		PolicyEpoch:  7,
		CatalogEpoch: 11,
	}
}

// visibleIDs 用 visibleClause 直接查询可见模型，按 ID 排序返回。
func (f *fixture) visibleIDs(t *testing.T, vis domain.VisibilityFilter) []domain.ModelID {
	t.Helper()
	clause, args := visibleClause(vis)
	rows, err := f.db.sql.Query(`SELECT m.id`+visibleFrom+` WHERE `+clause+` ORDER BY m.id`, args...)
	if err != nil {
		t.Fatalf("query visible: %v\nclause: %s", err, clause)
	}
	defer rows.Close()
	var out []domain.ModelID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, domain.ModelID(id))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// assertIDs 断言两个 ID 列表是同一集合（顺序无关；排序语义由专门用例检查）。
func assertIDs(t *testing.T, got []domain.ModelID, want ...domain.ModelID) {
	t.Helper()
	g := append([]domain.ModelID(nil), got...)
	w := append([]domain.ModelID(nil), want...)
	sort.Slice(g, func(i, j int) bool { return g[i] < g[j] })
	sort.Slice(w, func(i, j int) bool { return w[i] < w[j] })
	if len(g) != len(w) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range g {
		if g[i] != w[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
}

func contains(ids []domain.ModelID, want domain.ModelID) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

// seedModel 建立 root/source/model 三件套。
func seedModel(t *testing.T, db *DB, id domain.ModelID, name string, state domain.ModelState) {
	t.Helper()
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil &&
			!isDuplicateKey(err) {
			return err
		}
		src, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
			FileKind: domain.FileDir, Status: domain.SourceActive,
			CreatedAt: testNow, UpdatedAt: testNow,
		})
		if err != nil {
			return err
		}
		_, err = tx.Models().Create(ctx, domain.Model{
			ID: id, SourceID: src.ID, DisplayName: name, SearchKey: normalizeKey(name),
			State: state, CreatedAt: testNow, UpdatedAt: testNow,
		})
		return err
	})
	if err != nil {
		t.Fatalf("seed model %s: %v", id, err)
	}
}
