package migration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
)

// TestMariaDBToSQLiteRoundTrip 覆盖回滚路径：SQLite → MariaDB → SQLite 后数据仍然可用。
//
// 断言的是"回滚后的库能直接启动服务"：逐表计数、FTS 索引（触发器）已建、适配器读得出
// 同名模型与标签、根目录可信标记未丢失。
func TestMariaDBToSQLiteRoundTrip(t *testing.T) {
	srcPath, target := migrateForward(t)
	backPath := filepath.Join(t.TempDir(), "rollback.db")

	report, err := migrate.RunToSQLite(context.Background(), migrate.Config{
		FromDSN:      target,
		ToSQLitePath: backPath,
	})
	if err != nil {
		t.Fatalf("reverse migrate: %v", err)
	}
	if report.FTSRows == 0 {
		t.Fatal("反向迁移后 FTS 索引为空：models 插入没触发 trg_models_fts_ai")
	}

	maria := openMaria(t, target)
	back := openSQLite(t, backPath)

	// 1) 逐表计数一致（含 groups↔user_groups 的列名映射）
	assertSameCounts(t, maria, back)

	// 2) model_terms 不该被搬：SQLite 侧没有这张表，检索靠 FTS5 触发器
	if n := countQuery(t, back, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='model_terms'"); n != 0 {
		t.Fatalf("SQLite 侧不该有 model_terms 表（检索靠 FTS5），实际存在")
	}

	// 3) FTS 行数 == models 行数：证明触发器把索引建起来了
	models := countQuery(t, back, "SELECT COUNT(*) FROM models")
	fts := countQuery(t, back, "SELECT COUNT(*) FROM models_fts")
	if models == 0 {
		t.Fatal("models 为空：回滚库没搬到数据")
	}
	if fts != models {
		t.Fatalf("FTS 行数 %d != models 行数 %d（索引与目录脱节）", fts, models)
	}
	if n := countQuery(t, back, "SELECT COUNT(*) FROM models_fts WHERE models_fts MATCH 'miku'"); n != 1 {
		t.Fatalf("FTS 查 'miku' 命中 %d 条，预期 1 条", n)
	}

	// 4) 用 SQLite 适配器读：同名模型、标签、根目录可信标记都要在
	adb, err := sqlite.Open(backPath)
	if err != nil {
		t.Fatalf("open rollback db: %v", err)
	}
	defer func() { _ = adb.Close() }()

	var (
		model *domain.Model
		tags  []domain.Tag
		roots []domain.Root
	)
	ctx := context.Background()
	if err := adb.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, "mdl_1")
		if err != nil {
			return err
		}
		model = m
		if tags, err = tx.Models().TagsForModel(ctx, "mdl_1"); err != nil {
			return err
		}
		roots, err = tx.Roots().List(ctx)
		return err
	}); err != nil {
		t.Fatalf("read rollback db via adapter: %v", err)
	}
	if model.DisplayName != "初音未来 Miku" || model.State != domain.ModelPublished {
		t.Fatalf("回滚后的模型不对: %+v", model)
	}
	if model.PublishedRevisionID != "rev_1" {
		t.Fatalf("回滚后 published_revision_id 丢失: %q", model.PublishedRevisionID)
	}
	if len(tags) != 2 {
		t.Fatalf("回滚后标签数 %d，预期 2", len(tags))
	}
	if len(roots) != 1 || !roots[0].Trusted || roots[0].Path != "/srv/models" {
		t.Fatalf("回滚后根目录不对（trusted 丢失？）: %+v", roots)
	}

	// 5) 回滚库与原旧库逐表行数一致（真正意义上的"搬回去"）
	orig := openSQLite(t, srcPath)
	for _, p := range tablePairs {
		if got, want := countQuery(t, back, "SELECT COUNT(*) FROM "+p.sqlite),
			countQuery(t, orig, "SELECT COUNT(*) FROM "+p.sqlite); got != want {
			t.Errorf("%s：回滚库 %d 行 vs 原旧库 %d 行", p.sqlite, got, want)
		}
	}
}

// TestReverseRefusesNonEmptyTarget 覆盖回滚侧的"默认拒绝非空目标"。
func TestReverseRefusesNonEmptyTarget(t *testing.T) {
	_, target := migrateForward(t)
	backPath := filepath.Join(t.TempDir(), "rollback.db")
	cfg := migrate.Config{FromDSN: target, ToSQLitePath: backPath}
	if _, err := migrate.RunToSQLite(context.Background(), cfg); err != nil {
		t.Fatalf("first reverse migrate: %v", err)
	}
	if _, err := migrate.RunToSQLite(context.Background(), cfg); err == nil {
		t.Fatal("非空 SQLite 目标应被拒绝（需 --force）")
	}
}

// TestReverseDryRunCreatesNothing 覆盖回滚侧 dry-run：只统计源库，不创建目标文件。
func TestReverseDryRunCreatesNothing(t *testing.T) {
	_, target := migrateForward(t)
	backPath := filepath.Join(t.TempDir(), "rollback.db")

	report, err := migrate.RunToSQLite(context.Background(), migrate.Config{
		FromDSN:      target,
		ToSQLitePath: backPath,
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("reverse dry-run: %v", err)
	}
	if len(report.Tables) == 0 {
		t.Fatal("dry-run 应报告每张表的源行数")
	}
	for _, tr := range report.Tables {
		if tr.Copied != 0 {
			t.Fatalf("%s: dry-run 报告写入了 %d 行", tr.Name, tr.Copied)
		}
	}
	if n := countQuery(t, openMaria(t, target), "SELECT COUNT(*) FROM models"); n == 0 {
		t.Fatal("源库应仍有数据")
	}
	if fileExists(t, backPath) {
		t.Fatal("dry-run 不应创建目标 SQLite 文件")
	}
}
