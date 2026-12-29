package migration

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/migrate"
	"github.com/LynnLin-beep/YSMCloset/internal/modelversion"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/sqlite"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// 本文件覆盖 ADR 0003（版本组）与 ADR 0002（逐根文件名同步）的数据在迁移中的完整性。
//
// 起因是一次真实事故：internal/migrate 的 tables 里没有 model_groups，models 的映射也
// 停在 10 列（没有 group_id/version_label/version_sort/notes/group_locked），roots 少了
// filename_tags。迁移会"成功"，然后版本组、备注、人工归组、逐根同步开关全部消失——
// 而校验只数映射里那些表的行数，看不出来。
//
// 现在两道守卫，各有一条用例：
//   - 映射补齐（TestMigratePreservesVersionGroups 断言数据真的到了目标库）；
//   - 未映射的表/列默认让迁移失败（TestMigrateRefusesUnmappedSourceData）。

// seedGroupedSQLite 造一个"带版本组的历史库"：一个组三个版本 + 人工组标题 + 版本备注 +
// 开着的逐根文件名同步。
func seedGroupedSQLite(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "grouped.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	ctx := context.Background()
	pol := modelversion.DefaultPolicy()
	notes := "需要 YSM 1.21+"

	if err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{
			ID: "root_g", Path: "/srv/grouped", Label: "grouped", Enabled: true,
			Trusted: true, FilenameTags: true, DownloadEnabled: true, CreatedAt: base,
		}); err != nil {
			return err
		}
		for _, label := range []string{"1.0", "1.9", "1.10"} {
			parsed := modelversion.Parse(pol, "初音未来_"+label+".ysm")
			if parsed.VersionLabel == "" {
				t.Fatalf("用例前提：%q 应被识别出版本词元", label)
			}
			modelID := domain.ModelID("mdl_v" + strings.ReplaceAll(label, ".", "_"))
			sourceID := domain.SourceID("src_v" + strings.ReplaceAll(label, ".", "_"))
			revisionID := domain.RevisionID("rev_v" + strings.ReplaceAll(label, ".", "_"))

			if _, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: sourceID, RootID: "root_g", RelPath: "初音未来_" + label,
				FileKind: domain.FileDir, Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
				ContentDigest: "digest-" + label, CreatedAt: base, UpdatedAt: base,
			}); err != nil {
				return err
			}
			if _, err := tx.Models().Create(ctx, domain.Model{
				ID: modelID, SourceID: sourceID, DisplayName: "初音未来 " + label,
				SearchKey: "初音未来 " + label, State: domain.ModelPendingReview,
				RowVersion: 1, CreatedAt: base, UpdatedAt: base,
			}); err != nil {
				return err
			}
			// 版本归属：group_key/版本号/排序键都由 modelversion 算出（与 ingest 同一条路径）。
			if err := tx.Models().AssignGroup(ctx, modelID,
				parsed.GroupKey, parsed.Title, parsed.VersionLabel, parsed.VersionSort, base); err != nil {
				return err
			}
			if err := tx.Revisions().Create(ctx, domain.ModelRevision{
				RevisionSummary: domain.RevisionSummary{
					ID: revisionID, ModelID: modelID, Generation: 1,
					Capability: domain.CapabilitySet{
						Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable,
						Wheel: domain.CapabilityUnavailable,
					},
					CreatedAt: base,
				},
				InputDigest: "digest-" + label,
			}); err != nil {
				return err
			}
			// 版本备注只挂在 1.9 那一版上（按版本记录、不共享）。必须在 SetState 之前写：
			// SetState 会递增 row_version，之后再带旧版本号做 CAS 会被拒。
			if label == "1.9" {
				if _, err := tx.Models().PatchMetadata(ctx, modelID, 1,
					domain.MetadataPatch{Notes: &notes}, base); err != nil {
					return err
				}
			}
			if err := tx.Models().SetState(ctx, modelID, domain.ModelPublished, revPtr(string(revisionID)), nil, base); err != nil {
				return err
			}
		}
		// 人工改过组标题 ⇒ manual=1，迁移必须把它一起带过去。
		group, err := tx.Groups().Ensure(ctx, modelversion.Parse(pol, "初音未来_1.0.ysm").GroupKey,
			"初音未来（未改名）", base)
		if err != nil {
			return err
		}
		return tx.Groups().Rename(ctx, group.ID, "初音未来（人工）", base)
	}); err != nil {
		t.Fatalf("seed grouped sqlite: %v", err)
	}
	return path
}

// TestMigratePreservesVersionGroups 断言版本组/备注/逐根开关真的搬到了目标库，
// 并且物化组头在目标侧重算后与现算一致。
func TestMigratePreservesVersionGroups(t *testing.T) {
	srcPath := seedGroupedSQLite(t)
	target := testdb.Create(t)

	if _, err := migrate.Run(context.Background(), migrate.Config{
		SQLitePath: srcPath,
		TargetDSN:  target,
	}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	db, err := sql.Open("mysql", target)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer db.Close()

	// 组行、人工标题与 manual 标记。
	var groups int
	if err := db.QueryRow("SELECT COUNT(*) FROM model_groups").Scan(&groups); err != nil {
		t.Fatalf("count model_groups: %v", err)
	}
	if groups != 1 {
		t.Fatalf("model_groups=%d, want 1（整表没搬会得到 0）", groups)
	}
	var title string
	var manual bool
	if err := db.QueryRow(`SELECT title, manual FROM model_groups
		WHERE group_key = (SELECT group_key FROM model_groups LIMIT 1)`).Scan(&title, &manual); err != nil {
		t.Fatalf("read model_groups: %v", err)
	}
	if title != "初音未来（人工）" || !manual {
		t.Fatalf("组标题/人工标记没搬对: title=%q manual=%v", title, manual)
	}

	// 每个版本：归属、版本号、排序键。
	rows, err := db.Query(`SELECT id, group_id, version_label, version_sort, notes
		FROM models ORDER BY version_sort ASC`)
	if err != nil {
		t.Fatalf("read models: %v", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var id, groupID, label, notes string
		var sortKey int64
		if err := rows.Scan(&id, &groupID, &label, &sortKey, &notes); err != nil {
			t.Fatalf("scan model: %v", err)
		}
		seen[id] = true
		if groupID == "" {
			t.Fatalf("%s: group_id 丢了（迁成了未分组）", id)
		}
		want := map[string]string{"mdl_v1_0": "1.0", "mdl_v1_9": "1.9", "mdl_v1_10": "1.10"}[id]
		if want == "" {
			t.Fatalf("意外的模型 %q", id)
		}
		if label != want {
			t.Fatalf("%s: version_label=%q, want %q", id, label, want)
		}
		if sortKey == 0 {
			t.Fatalf("%s: version_sort=0（版本排序键没搬，1.10 会被排到 1.9 前面）", id)
		}
		if id == "mdl_v1_9" && notes != "需要 YSM 1.21+" {
			t.Fatalf("版本备注没搬: %q", notes)
		}
		if id != "mdl_v1_9" && notes != "" {
			t.Fatalf("%s: 备注不该被复制到别的版本: %q", id, notes)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate models: %v", err)
	}
	if len(seen) != 3 {
		t.Fatalf("迁到 %d 个模型，want 3", len(seen))
	}

	// 物化组头：目标侧重算过，必须恰好一个头，计数 3。
	var heads int
	var count int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM models WHERE is_group_head = 1),
		(SELECT MAX(group_version_count) FROM models)`).Scan(&heads, &count); err != nil {
		t.Fatalf("read heads: %v", err)
	}
	if heads != 1 || count != 3 {
		t.Fatalf("heads=%d count=%d, want 1/3（物化组头没重算会让组内版本重复出现或消失）", heads, count)
	}

	// 逐根文件名同步开关（ADR 0002）：丢了等于把开过的同步悄悄关掉。
	var filenameTags bool
	if err := db.QueryRow(`SELECT filename_tags FROM roots WHERE id = 'root_g'`).Scan(&filenameTags); err != nil {
		t.Fatalf("read roots.filename_tags: %v", err)
	}
	if !filenameTags {
		t.Fatal("roots.filename_tags 丢了")
	}
}

// TestMigrateRefusesUnmappedSourceData 钉住"未映射就失败"这条守卫本身。
//
// 形状模拟"下一个人加了表/列但忘了补映射"：源库里多一张非空表、多一列，
// 迁移必须**拒绝**并点名，除非显式 AllowUnmapped（此时进 Warnings）。
func TestMigrateRefusesUnmappedSourceData(t *testing.T) {
	srcPath := seedGroupedSQLite(t)

	raw, err := sql.Open("sqlite", "file:"+srcPath)
	if err != nil {
		t.Fatalf("open sqlite raw: %v", err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TABLE future_feature (id TEXT NOT NULL PRIMARY KEY, payload TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO future_feature (id, payload) VALUES ('f1', 'x')`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := raw.Exec(`ALTER TABLE models ADD COLUMN future_hint TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatalf("alter models: %v", err)
	}

	ctx := context.Background()
	_, err = migrate.Run(ctx, migrate.Config{SQLitePath: srcPath, TargetDSN: testdb.Create(t)})
	if err == nil {
		t.Fatal("源库有未映射的表/列时必须失败，否则就是静默丢数据")
	}
	for _, want := range []string{"future_feature", "future_hint"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息应点名 %q，实际: %v", want, err)
		}
	}

	// 显式承认之后可以继续，但必须留下告警（运维要知道丢了什么）。
	report, err := migrate.Run(ctx, migrate.Config{
		SQLitePath:    srcPath,
		TargetDSN:     testdb.Create(t),
		AllowUnmapped: true,
	})
	if err != nil {
		t.Fatalf("allow-unmapped 迁移应成功: %v", err)
	}
	warned := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "future_feature") && strings.Contains(w, "future_hint") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("--allow-unmapped 必须在 Warnings 里列出被丢弃的内容，实际: %v", report.Warnings)
	}
}
