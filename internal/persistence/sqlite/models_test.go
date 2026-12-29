package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func withTx(t *testing.T, db *DB, fn func(ctx context.Context, tx app.Tx) error) error {
	t.Helper()
	return db.WithTx(context.Background(), fn)
}

// seedModel 建立 root/source/model 三件套，返回模型在库中的版本号。
func seedModel(t *testing.T, db *DB, id domain.ModelID, name string, state domain.ModelState) {
	t.Helper()
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil &&
			!isConstraint(err) {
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

func isConstraint(err error) bool {
	return err != nil && (errors.Is(err, domain.ErrValidation) || containsString(err.Error(), "UNIQUE"))
}

func containsString(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestPatchMetadataEnforcesRowVersion(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	newName := "Miku Hatsune"
	var version int64
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		version, err = tx.Models().PatchMetadata(ctx, "model-1", 1, domain.MetadataPatch{DisplayName: &newName}, testNow)
		return err
	})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if version != 2 {
		t.Fatalf("row_version = %d, want 2", version)
	}

	// 过期版本 → 412 语义。
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, "model-1", 1, domain.MetadataPatch{DisplayName: &newName}, testNow)
		return err
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("stale patch err = %v, want ErrPreconditionFailed", err)
	}

	// 不存在的模型 → 404 语义（不是 412）。
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, "model-missing", 1, domain.MetadataPatch{DisplayName: &newName}, testNow)
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing model patch err = %v, want ErrNotFound", err)
	}

	var got *domain.Model
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		got, err = tx.Models().Get(ctx, "model-1")
		return err
	})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.DisplayName != newName || got.RowVersion != 2 {
		t.Fatalf("model = %+v, want display name updated and row_version 2", got)
	}
	if !got.UpdatedAt.Equal(testNow) {
		t.Fatalf("updated_at = %v, want %v", got.UpdatedAt, testNow)
	}
}

func TestSetStateBumpsRowVersionAndCatalogEpoch(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPendingReview)

	var before int64
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, catalog, err := tx.Settings().Epochs(ctx)
		before = catalog
		return err
	}); err != nil {
		t.Fatalf("epochs: %v", err)
	}

	revID := domain.RevisionID("rev-1")
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{ID: revID, ModelID: "model-1", Generation: 1, CreatedAt: testNow},
			InputDigest:     "digest",
		}); err != nil {
			return err
		}
		return tx.Models().SetState(ctx, "model-1", domain.ModelPublished, &revID, nil, testNow.Add(time.Second))
	})
	if err != nil {
		t.Fatalf("set state: %v", err)
	}

	var (
		model *domain.Model
		after int64
	)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		model, err = tx.Models().Get(ctx, "model-1")
		if err != nil {
			return err
		}
		_, after, err = tx.Settings().Epochs(ctx)
		return err
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if model.State != domain.ModelPublished || model.PublishedRevisionID != revID {
		t.Fatalf("model = %+v, want published with revision", model)
	}
	if model.RowVersion != 2 {
		t.Fatalf("row_version = %d, want 2", model.RowVersion)
	}
	if after != before+1 {
		t.Fatalf("catalog epoch = %d, want %d", after, before+1)
	}
}

func TestPublishGenerationCAS(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPendingReview)

	revID := domain.RevisionID("rev-1")
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{ID: revID, ModelID: "model-1", Generation: 3, CreatedAt: testNow},
			InputDigest:     "digest",
		})
	}); err != nil {
		t.Fatalf("create revision: %v", err)
	}

	// 代次不符 → 412。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Publish(ctx, revID, 2, testNow)
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("publish stale generation err = %v, want ErrPreconditionFailed", err)
	}

	var catalogBefore int64
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, c, err := tx.Settings().Epochs(ctx)
		catalogBefore = c
		return err
	}); err != nil {
		t.Fatalf("epochs: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Publish(ctx, revID, 3, testNow.Add(time.Second))
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	var (
		rev          *domain.ModelRevision
		model        *domain.Model
		catalogAfter int64
	)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		if rev, err = tx.Revisions().Get(ctx, revID); err != nil {
			return err
		}
		if model, err = tx.Models().Get(ctx, "model-1"); err != nil {
			return err
		}
		_, catalogAfter, err = tx.Settings().Epochs(ctx)
		return err
	}); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if rev.PublishedAt == nil || !rev.PublishedAt.Equal(testNow.Add(time.Second)) {
		t.Fatalf("published_at = %v, want %v", rev.PublishedAt, testNow.Add(time.Second))
	}
	if model.PublishedRevisionID != revID {
		t.Fatalf("model published pointer = %q, want %q", model.PublishedRevisionID, revID)
	}
	if model.RowVersion != 2 {
		t.Fatalf("row_version = %d, want 2", model.RowVersion)
	}
	if catalogAfter != catalogBefore+1 {
		t.Fatalf("catalog epoch = %d, want %d", catalogAfter, catalogBefore+1)
	}

	// 不存在的版本 → 404。
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Revisions().Publish(ctx, "rev-missing", 1, testNow)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("publish missing err = %v, want ErrNotFound", err)
	}
}

func TestModelsFTSTracksInsertsUpdatesAndDeletes(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku Hatsune", domain.ModelPublished)

	countFTS := func() int {
		var n int
		if err := db.sql.QueryRow(`SELECT COUNT(*) FROM models_fts`).Scan(&n); err != nil {
			t.Fatalf("count models_fts: %v", err)
		}
		return n
	}
	if got := countFTS(); got != 1 {
		t.Fatalf("models_fts rows = %d, want 1", got)
	}

	// 改名 + 重算检索键后，旧词不再命中、新词命中。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		patched := "Kitsune"
		newVersion, err := tx.Models().PatchMetadata(ctx, "model-1", 1, domain.MetadataPatch{DisplayName: &patched}, testNow)
		if err != nil {
			return err
		}
		_ = newVersion
		return tx.Models().UpdateSearchKey(ctx, "model-1", "kitsune")
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}

	match := func(term string) int {
		var n int
		if err := db.sql.QueryRow(`SELECT COUNT(*) FROM models_fts WHERE models_fts MATCH ?`, term).Scan(&n); err != nil {
			t.Fatalf("match %q: %v", term, err)
		}
		return n
	}
	if got := match(`"kitsune"*`); got != 1 {
		t.Fatalf("kitsune matches = %d, want 1", got)
	}
	if got := match(`"miku"*`); got != 0 {
		t.Fatalf("stale term still matches: %d", got)
	}
	if got := countFTS(); got != 1 {
		t.Fatalf("models_fts rows = %d after update, want 1", got)
	}

	// 删除模型（例如来源被清理）后索引不得残留。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := sqlTxOf(tx).ExecContext(ctx, `DELETE FROM models WHERE id = ?`, "model-1")
		return err
	}); err != nil {
		t.Fatalf("delete model: %v", err)
	}
	if got := countFTS(); got != 0 {
		t.Fatalf("models_fts rows = %d after delete, want 0", got)
	}
}

func TestListPendingRedactsWithoutGroupAccess(t *testing.T) {
	db := openTestDB(t)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "group-a", Name: "a", CreatedAt: testNow}); err != nil {
			return err
		}
		if err := tx.Tags().Create(ctx, domain.Tag{ID: "tag-restricted", Type: domain.TagCustom, Name: "R", Canonical: "r"}); err != nil {
			return err
		}
		if err := tx.Policies().Set(ctx, "tag-restricted", []domain.GroupID{"group-a"}, testNow); err != nil {
			return err
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		src, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src-1", RootID: "root", RelPath: "pending", FileKind: domain.FileDir,
			Status: domain.SourceActive, CreatedAt: testNow, UpdatedAt: testNow,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: "model-pending", SourceID: src.ID, DisplayName: "Secret Model",
			State: domain.ModelPendingReview, CreatedAt: testNow, UpdatedAt: testNow,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, "model-pending", 1,
			domain.MetadataPatch{AddTags: []domain.TagID{"tag-restricted"}}, testNow); err != nil {
			return err
		}
		revID := domain.RevisionID("rev-1")
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID: revID, ModelID: "model-pending", Generation: 1, FormatFamily: "ysm_v2",
				Capability:  domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityOK},
				Diagnostics: []domain.Diagnostic{{Code: "PARTIAL_ANIMATION"}}, CreatedAt: testNow,
			},
			InputDigest: "digest",
		}); err != nil {
			return err
		}
		return tx.Models().SetState(ctx, "model-pending", domain.ModelPendingReview, nil, &revID, testNow)
	}); err != nil {
		t.Fatalf("seed pending: %v", err)
	}

	list := func(groups ...domain.GroupID) []domain.ReviewItem {
		t.Helper()
		var items []domain.ReviewItem
		err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			var err error
			items, err = tx.Models().ListPending(ctx, domain.VisibilityFilter{
				UserID: "admin", Role: domain.RoleAdmin, GroupIDs: groups,
			}, nil, 10)
			return err
		})
		if err != nil {
			t.Fatalf("ListPending: %v", err)
		}
		return items
	}

	redacted := list()
	if len(redacted) != 1 {
		t.Fatalf("pending items = %d, want 1", len(redacted))
	}
	item := redacted[0]
	if !item.Redacted {
		t.Fatal("pending item without group access must be redacted")
	}
	if item.DisplayName != "" || item.FormatFamily != "" || len(item.Diagnostics) != 0 {
		t.Fatalf("redacted item leaked metadata: %+v", item)
	}
	if item.ModelID != "model-pending" || item.RevisionID != "rev-1" || item.State != domain.ModelPendingReview {
		t.Fatalf("redacted item lost identity fields: %+v", item)
	}

	visible := list("group-a")
	if len(visible) != 1 {
		t.Fatalf("pending items for group A = %d, want 1", len(visible))
	}
	item = visible[0]
	if item.Redacted {
		t.Fatal("admin with the required group must see pending metadata")
	}
	if item.DisplayName != "Secret Model" || item.FormatFamily != "ysm_v2" {
		t.Fatalf("unredacted item = %+v", item)
	}
	if item.Capability.Static != domain.CapabilityOK {
		t.Fatalf("capability = %+v, want static ok", item.Capability)
	}
	if len(item.Diagnostics) != 1 || item.Diagnostics[0].Code != "PARTIAL_ANIMATION" {
		t.Fatalf("diagnostics = %+v", item.Diagnostics)
	}
	if !item.SubmittedAt.Equal(testNow) {
		t.Fatalf("submitted at = %v, want %v", item.SubmittedAt, testNow)
	}
}

func TestDetailHidesInvisibleModels(t *testing.T) {
	f := newFixture(t)

	var detail *domain.ModelDetail
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		var err error
		detail, err = tx.Models().Detail(ctx, f.vis(f.groupA), f.modelA)
		return err
	}); err != nil {
		t.Fatalf("detail: %v", err)
	}
	if detail.ID != f.modelA || len(detail.Tags) == 0 {
		t.Fatalf("detail = %+v, want model A with tags", detail)
	}
	if detail.SourceStatus != domain.SourceActive {
		t.Fatalf("source status = %s", detail.SourceStatus)
	}
	if detail.PreviewUnavailableReason != previewUnavailableReason {
		t.Fatalf("preview reason = %q, want %q without a published revision",
			detail.PreviewUnavailableReason, previewUnavailableReason)
	}

	// 不可见与不存在对外一致：都是 ErrNotFound。
	for _, tc := range []struct {
		name string
		vis  domain.VisibilityFilter
		id   domain.ModelID
	}{
		{"restricted by other group", f.vis(f.groupA), f.modelB},
		{"missing", f.vis(f.groupA), "model-missing"},
		{"pending", f.vis(f.groupA, f.groupB), f.modelPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
				_, err := tx.Models().Detail(ctx, tc.vis, tc.id)
				return err
			})
			if !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("detail err = %v, want ErrNotFound", err)
			}
		})
	}
}

// sqlTxOf 暴露事务内的 *sql.Tx，仅供测试模拟运维 SQL（例如来源清理时的级联删除）。
func sqlTxOf(t app.Tx) *sql.Tx { return t.(*tx).sqlTx }

func TestPatchMetadataBumpsCatalogEpoch(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	var before int64
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, c, err := tx.Settings().Epochs(ctx)
		before = c
		return err
	}); err != nil {
		t.Fatalf("epochs: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{ID: "tag-x", Type: domain.TagCustom, Name: "X", Canonical: "x"}); err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{AddTags: []domain.TagID{"tag-x"}}, testNow); err != nil {
			return err
		}
		_, after, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		if after != before+1 {
			t.Fatalf("catalog epoch = %d, want %d after a metadata patch", after, before+1)
		}
		return nil
	}); err != nil {
		t.Fatalf("patch with epoch: %v", err)
	}
}

// TestStateChangesBumpCatalogEpoch 钉住「改变可见集的写入必须递增目录代次」。
//
// 为什么值得单独一条：检索的分面/总数缓存键里含 catalogEpoch，只有写路径 bump 才会失效。
// 漏一条路径的后果**不是报错**，而是"分面徽标与总数偏旧一整个缓存周期"——刚被审走
// （published → pending）的模型还会被算进计数，属于计数侧信道；而审核流转正是最容易被
// 忽略的那条（ingest 逐来源发布时只改状态）。
//
// 这条断言把"ingest 置 pending 会不会 bump"从注释里的假设变成可回归的事实。
func TestStateChangesBumpCatalogEpoch(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "mdl-epoch", "epoch", domain.ModelPublished)

	var before, after int64
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, catalog, err := tx.Settings().Epochs(ctx)
		before = catalog
		return err
	}); err != nil {
		t.Fatalf("read epochs: %v", err)
	}

	// published → pending：模型对所有人不再可见（审核流转的形状）。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().SetState(ctx, "mdl-epoch", domain.ModelPendingReview, nil, nil, testNow)
	}); err != nil {
		t.Fatalf("SetState: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, catalog, err := tx.Settings().Epochs(ctx)
		after = catalog
		return err
	}); err != nil {
		t.Fatalf("read epochs: %v", err)
	}
	if after == before {
		t.Fatalf("SetState 没有递增目录代次（%d → %d）：分面/总数缓存不会失效，"+
			"看不见的模型会被继续算进计数", before, after)
	}
}
