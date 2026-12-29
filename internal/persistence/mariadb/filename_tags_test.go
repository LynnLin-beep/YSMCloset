package mariadb

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件覆盖 ADR 0002（文件名 ↔ 自定义标签双向同步）在 MariaDB 适配器里的两件事：
//   - roots.filename_tags 列：默认 0、可开关、Create 写入；
//   - sources.Rename：只改 rel_path/updated_at（rel_path_hash 由生成列自动重算），
//     唯一键冲突 → domain.ErrPreconditionFailed。

// TestRootFilenameTags 覆盖列的默认值、写入、开关与持久化。
func TestRootFilenameTags(t *testing.T) {
	dsn, _, _ := openRawTestDB(t)
	ctx := context.Background()

	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Create 必须把 FilenameTags 写进新列（默认 false，这里显式开）。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{
			ID: "root-ft", Path: "/library-ft", Label: "ft",
			Enabled: true, FilenameTags: true, CreatedAt: testNow,
		})
	}); err != nil {
		t.Fatalf("create root: %v", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-ft")
		if err != nil {
			return err
		}
		if !root.FilenameTags {
			t.Fatalf("created root filenameTags = false, want true")
		}
		// 关掉：开关必须双向可写。
		return tx.Roots().SetFilenameTags(ctx, "root-ft", false)
	}); err != nil {
		t.Fatalf("disable filename tags: %v", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-ft")
		if err != nil {
			return err
		}
		if root.FilenameTags {
			t.Fatalf("after SetFilenameTags(false) filenameTags = true")
		}
		list, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		if len(list) != 1 || list[0].FilenameTags {
			t.Fatalf("roots = %+v, want single root with filenameTags=false", list)
		}
		return tx.Roots().SetFilenameTags(ctx, "root-ft", true)
	}); err != nil {
		t.Fatalf("re-enable filename tags: %v", err)
	}

	// 不存在的根：与 SetTrusted 同风格，返回 ErrNotFound。
	err = db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().SetFilenameTags(ctx, "root-missing", true)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing root err = %v, want ErrNotFound", err)
	}

	// 默认值来自 DDL：绕过 Create 直接插一行（不写 filename_tags），读回必须是 false。
	if _, err := db.sql.ExecContext(ctx,
		`INSERT INTO roots (id, path, label, enabled, trusted, created_at) VALUES (?, ?, '', 1, 0, ?)`,
		"root-default", "/library-default", micro(testNow)); err != nil {
		t.Fatalf("raw insert root without filename_tags: %v", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-default")
		if err != nil {
			return err
		}
		if root.FilenameTags {
			t.Fatalf("default filenameTags = true, want false (DDL DEFAULT 0)")
		}
		return nil
	}); err != nil {
		t.Fatalf("default filename tags: %v", err)
	}

	// 重开库：开关必须已经落盘。
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-ft")
		if err != nil {
			return err
		}
		if !root.FilenameTags {
			t.Fatalf("reopened filenameTags = false, want persisted true")
		}
		return nil
	}); err != nil {
		t.Fatalf("reopen check: %v", err)
	}
}

// TestSourceRename 覆盖改名语义：只动 rel_path/updated_at、幂等、冲突与不存在。
func TestSourceRename(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	renameAt := testNow.Add(10 * time.Minute)

	// 两个来源：src-1 将被改名，src-2 占住一个目标路径。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{
			ID: "root-1", Path: "/library", Enabled: true, FilenameTags: true, CreatedAt: testNow,
		}); err != nil {
			return err
		}
		for _, s := range []domain.Source{
			{ID: "src-1", RootID: "root-1", RelPath: "models/aa_bb.ysm", FileKind: domain.FileYSM,
				SizeBytes: 10, MTimeNS: 1, ContentDigest: "digest-1", Generation: 3,
				Status: domain.SourceActive, ScanGeneration: 2, CreatedAt: testNow, UpdatedAt: testNow},
			{ID: "src-2", RootID: "root-1", RelPath: "models/occupied.ysm", FileKind: domain.FileYSM,
				SizeBytes: 20, MTimeNS: 2, ContentDigest: "digest-2", Generation: 4,
				Status: domain.SourceActive, ScanGeneration: 2, CreatedAt: testNow, UpdatedAt: testNow},
		} {
			if _, err := tx.Sources().Upsert(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sources: %v", err)
	}

	var before, before2 *domain.Source
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		src, err := tx.Sources().Get(ctx, "src-1")
		if err != nil {
			return err
		}
		before = src
		src2, err := tx.Sources().Get(ctx, "src-2")
		if err != nil {
			return err
		}
		before2 = src2
		return nil
	}); err != nil {
		t.Fatalf("read source before rename: %v", err)
	}

	// 成功改名：新路径可查、旧路径不存在、身份字段原样保留。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, "src-1", "models/aa_bb_cc.ysm", renameAt)
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		moved, err := tx.Sources().ByPath(ctx, "root-1", "models/aa_bb_cc.ysm")
		if err != nil {
			return err
		}
		if moved.ID != "src-1" {
			t.Fatalf("renamed source id = %q, want src-1", moved.ID)
		}
		if moved.RelPath != "models/aa_bb_cc.ysm" {
			t.Fatalf("renamed relPath = %q", moved.RelPath)
		}
		if !moved.CreatedAt.Equal(before.CreatedAt) {
			t.Fatalf("createdAt = %v, want unchanged %v", moved.CreatedAt, before.CreatedAt)
		}
		if !moved.UpdatedAt.Equal(renameAt) {
			t.Fatalf("updatedAt = %v, want %v", moved.UpdatedAt, renameAt)
		}
		if moved.Generation != before.Generation || moved.ContentDigest != before.ContentDigest ||
			moved.SizeBytes != before.SizeBytes || moved.MTimeNS != before.MTimeNS ||
			moved.Status != before.Status || moved.RootID != before.RootID {
			t.Fatalf("rename touched more than rel_path: before=%+v after=%+v", before, moved)
		}
		if _, err := tx.Sources().ByPath(ctx, "root-1", "models/aa_bb.ysm"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("old path err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify rename: %v", err)
	}

	// 幂等：改成当前路径视为成功。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, "src-1", "models/aa_bb_cc.ysm", renameAt.Add(time.Minute))
	}); err != nil {
		t.Fatalf("idempotent rename: %v", err)
	}
	// 再来一次「连 updated_at 都没变」的调用：ClientFoundRows 下匹配行数是 1，
	// 不能误报 ErrNotFound。
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, "src-1", "models/aa_bb_cc.ysm", renameAt.Add(time.Minute))
	}); err != nil {
		t.Fatalf("no-op rename (identical values) = %v, want nil", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		list, err := tx.Sources().ListByRoot(ctx, "root-1")
		if err != nil {
			return err
		}
		if len(list) != 2 {
			t.Fatalf("sources = %d, want 2 (idempotent rename must not duplicate)", len(list))
		}
		return nil
	}); err != nil {
		t.Fatalf("verify idempotent rename: %v", err)
	}

	// 冲突：同根下目标路径已被 src-2 占用 → ErrPreconditionFailed 且原路径不动。
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, "src-2", "models/aa_bb_cc.ysm", renameAt)
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("conflict err = %v, want ErrPreconditionFailed", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		src, err := tx.Sources().Get(ctx, "src-2")
		if err != nil {
			return err
		}
		if src.RelPath != "models/occupied.ysm" {
			t.Fatalf("relPath after failed rename = %q, want unchanged models/occupied.ysm", src.RelPath)
		}
		if !src.UpdatedAt.Equal(before2.UpdatedAt) {
			t.Fatalf("updatedAt after failed rename = %v, want unchanged %v", src.UpdatedAt, before2.UpdatedAt)
		}
		byPath, err := tx.Sources().ByPath(ctx, "root-1", "models/occupied.ysm")
		if err != nil {
			return err
		}
		if byPath.ID != "src-2" {
			t.Fatalf("oldsrc path owner = %q, want src-2", byPath.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify failed rename left row intact: %v", err)
	}

	// 不存在的 ID → ErrNotFound。
	err = db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, "src-missing", "models/x.ysm", renameAt)
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing source rename err = %v, want ErrNotFound", err)
	}
}

// TestFilenameTagsMigrationOnExistingDatabase 演练「已有数据的旧库」升级：
// 先把 0003 之前的迁移应用到带数据的库，再用当前 Open 跑全量迁移。
func TestFilenameTagsMigrationOnExistingDatabase(t *testing.T) {
	target := filenameTagsMigration(t)
	dsn, _, _ := openRawTestDB(t)
	ctx := context.Background()

	pool, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer pool.Close()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	if err := ensureMigrationTable(ctx, pool); err != nil {
		t.Fatalf("ensureMigrationTable: %v", err)
	}
	for _, m := range migrations {
		if m.version >= target.version {
			break
		}
		if err := applyMigration(ctx, pool, m, testNow); err != nil {
			t.Fatalf("pre-apply %s: %v", m.name, err)
		}
	}
	// 旧库里的既有行：升级后 filename_tags 必须是 0，且其余字段不受影响。
	if _, err := pool.ExecContext(ctx,
		`INSERT INTO roots (id, path, label, enabled, trusted, created_at) VALUES (?, ?, ?, 1, 1, ?)`,
		"root-old", "/legacy", "legacy", micro(testNow)); err != nil {
		t.Fatalf("seed legacy root: %v", err)
	}
	// 升级前新列为不存在（否则本用例没有意义）。
	if _, err := pool.ExecContext(ctx, `SELECT filename_tags FROM roots`); err == nil {
		t.Fatalf("column filename_tags already exists before migration %s", target.name)
	}

	db, err := Open(dsn)
	if err != nil {
		t.Fatalf("upgrade Open: %v", err)
	}
	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		root, err := tx.Roots().Get(ctx, "root-old")
		if err != nil {
			return err
		}
		if root.FilenameTags {
			t.Fatalf("legacy root filenameTags = true, want default false")
		}
		if root.Path != "/legacy" || root.Label != "legacy" || !root.Enabled || !root.Trusted {
			t.Fatalf("legacy root mutated by migration: %+v", root)
		}
		return nil
	}); err != nil {
		t.Fatalf("read legacy root after upgrade: %v", err)
	}
	assertAppliedMigrations(t, db, len(migrations))
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 再次打开：迁移不重复应用。
	db, err = Open(dsn)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer db.Close()
	assertAppliedMigrations(t, db, len(migrations))
}

// filenameTagsMigration 取出 roots.filename_tags 的迁移（不按编号硬编码，便于后续续号）。
func filenameTagsMigration(t *testing.T) migration {
	t.Helper()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	for _, m := range migrations {
		if strings.Contains(m.name, "roots_filename_tags") {
			return m
		}
	}
	t.Fatalf("no roots_filename_tags migration found")
	return migration{}
}
