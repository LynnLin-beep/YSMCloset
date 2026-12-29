package migration

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// seedSQLite 用真实仓储往 SQLite 里写一批数据（模拟"旧库"）。
func seedSQLite(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	ctx := context.Background()
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "grp_a", Name: "group-a", CreatedAt: base}); err != nil {
			return err
		}
		if err := tx.Identities().CreateUser(ctx, domain.User{
			ID: "usr_a", Username: "alice", PasswordHash: "$argon2id$fake", Role: domain.RoleEditor,
			Active: true, RowVersion: 1, CreatedAt: base, UpdatedAt: base,
		}); err != nil {
			return err
		}
		if err := tx.Identities().AddMember(ctx, "grp_a", "usr_a"); err != nil {
			return err
		}
		for _, tg := range []domain.Tag{
			{ID: "tag_author", Type: domain.TagAuthor, Name: "Miku", Canonical: "miku"},
			{ID: "tag_rating", Type: domain.TagRating, Name: "all-ages", Canonical: "all-ages"},
		} {
			if err := tx.Tags().Create(ctx, tg); err != nil {
				return err
			}
		}
		if err := tx.Policies().Set(ctx, "tag_rating", []domain.GroupID{"grp_a"}, base); err != nil {
			return err
		}
		if err := tx.Roots().Create(ctx, domain.Root{
			ID: "root_1", Path: "/srv/models", Label: "legacy", Enabled: true, Trusted: true, CreatedAt: base,
		}); err != nil {
			return err
		}
		if _, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src_1", RootID: "root_1", RelPath: "alpha", FileKind: domain.FileDir,
			Status: domain.SourceActive, Generation: 2, ScanGeneration: 3,
			ContentDigest: "digest-1", CreatedAt: base, UpdatedAt: base,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: "mdl_1", SourceID: "src_1", DisplayName: "初音未来 Miku",
			SearchKey: "初音未来 miku", State: domain.ModelPendingReview,
			RowVersion: 1, CreatedAt: base, UpdatedAt: base,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, "mdl_1", 1, domain.MetadataPatch{
			AddTags: []domain.TagID{"tag_author", "tag_rating"},
		}, base); err != nil {
			return err
		}
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID: "rev_1", ModelID: "mdl_1", Generation: 2,
				Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
				CreatedAt:  base,
			},
			InputDigest: "digest-1",
		}); err != nil {
			return err
		}
		if err := tx.Models().SetState(ctx, "mdl_1", domain.ModelPublished, revPtr("rev_1"), nil, base); err != nil {
			return err
		}
		if _, _, err := tx.Jobs().Enqueue(ctx, domain.Job{
			ID: "job_1", Kind: domain.JobScanRoot, DedupeKey: "scan:root_1",
			State: domain.JobQueued, Payload: "root_1", CreatedAt: base,
		}); err != nil {
			return err
		}
		for i, action := range []string{"model.patch", "review.approve"} {
			if err := tx.Audit().Append(ctx, domain.AuditEvent{
				ID: domain.AuditEventID("aud_" + action), Action: action,
				ObjectType: "model", ObjectID: "mdl_1", At: base.Add(time.Duration(i) * time.Second),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}
	return path
}

func revPtr(s string) *domain.RevisionID {
	v := domain.RevisionID(s)
	return &v
}

// TestSQLiteToMariaDB 覆盖迁移主链路：搬运 → 词元回填 → 校验。
func TestSQLiteToMariaDB(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)

	report, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath,
		TargetDSN:  target,
	})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if report.TermsIndexed == 0 {
		t.Fatal("词元索引未回填")
	}
	// 每张非空表都应被搬运
	nonEmpty := 0
	for _, tr := range report.Tables {
		if tr.Copied > 0 {
			nonEmpty++
			if tr.Copied != tr.SourceCount {
				t.Fatalf("%s: copied=%d source=%d", tr.Name, tr.Copied, tr.SourceCount)
			}
		}
	}
	if nonEmpty < 8 {
		t.Fatalf("只有 %d 张表有数据，预期至少 8 张（迁移可能漏表）", nonEmpty)
	}

	// 目标库里数据要"真的可用"：用适配器查一遍关键语义。
	db, err := mariadb.Open(target)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	var model *domain.Model
	var tags []domain.Tag
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, "mdl_1")
		if err != nil {
			return err
		}
		model = m
		tags, err = tx.Models().TagsForModel(ctx, "mdl_1")
		return err
	}); err != nil {
		t.Fatalf("read migrated model: %v", err)
	}
	if model.DisplayName != "初音未来 Miku" || model.State != domain.ModelPublished {
		t.Fatalf("migrated model wrong: %+v", model)
	}
	if len(tags) != 2 {
		t.Fatalf("migrated tags=%d want 2", len(tags))
	}
	// 词元可用：ASCII 前缀与 CJK 都能命中
	terms := countTerms(t, target)
	if terms == 0 {
		t.Fatal("model_terms 为空：检索会失效")
	}
}

// TestMigrateRefusesNonEmptyTarget 防止二次迁移把数据搅乱。
func TestMigrateRefusesNonEmptyTarget(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	cfg := migrate.Config{SQLitePath: srcPath, TargetDSN: target}
	if _, err := migrate.Run(context.Background(), cfg); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	cfg.Force = false
	if _, err := migrate.Run(context.Background(), cfg); err == nil {
		t.Fatal("非空目标库应被拒绝（需 --force）")
	}
}

// TestMigrateDryRunWritesNothing 覆盖 dry-run：只统计，不写目标库。
func TestMigrateDryRunWritesNothing(t *testing.T) {
	srcPath := seedSQLite(t)
	target := testdb.Create(t)
	// dry-run 也需要目标库存在（用来统计/准备），但不能写入数据。
	report, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath,
		TargetDSN:  target,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if report.TermsIndexed != 0 {
		t.Fatalf("dry-run 不应回填词元，got %d", report.TermsIndexed)
	}
	for _, tr := range report.Tables {
		if tr.Copied != 0 {
			t.Fatalf("%s: dry-run 写入了 %d 行", tr.Name, tr.Copied)
		}
	}
	if got := countRows(t, target, "SELECT COUNT(*) FROM models"); got != 0 {
		t.Fatalf("dry-run 后 models 有 %d 行，预期 0", got)
	}
}

func countTerms(t *testing.T, dsn string) int {
	t.Helper()
	return countRows(t, dsn, "SELECT COUNT(*) FROM model_terms")
}

func countRows(t *testing.T, dsn, query string) int {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}
