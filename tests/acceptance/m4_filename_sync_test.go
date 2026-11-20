package acceptance

import (
	"archive/zip"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// mkOpaquePNG 返回一个 8x8 不透明 PNG 的字节（与合成样本一致，保证能渲染/解码通过）。
func readFixtureTexture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixtureDir(t, "plain-dir"), "alpha", "texture.png"))
	if err != nil {
		t.Fatalf("read fixture texture: %v", err)
	}
	return data
}

// writePlainModelDir 在 dst 目录写一个明文模型包（geometry + animation + texture）。
func writePlainModelDir(t *testing.T, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dst, err)
	}
	for _, name := range []string{"geometry.json", "animation.json"} {
		data, err := os.ReadFile(filepath.Join(fixtureDir(t, "plain-dir"), "alpha", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dst, "texture.png"), readFixtureTexture(t), 0o644); err != nil {
		t.Fatalf("write texture: %v", err)
	}
}

// writeZipFromDir 把目录打包成 zip（保持一层目录包装）。
func writeZipFromDir(t *testing.T, srcDir, dstZip string) {
	t.Helper()
	out, err := os.Create(dstZip)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	var files []string
	if err := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files = append(files, path)
		return nil
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}
	sort.Strings(files)
	for _, p := range files {
		rel, err := filepath.Rel(filepath.Dir(srcDir), p)
		if err != nil {
			t.Fatalf("rel: %v", err)
		}
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			t.Fatalf("zip create: %v", err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
}

// enableFilenameTags 开启某根的文件名同步（管理员 PATCH）。
func (e *env) enableFilenameTags(t *testing.T, s *session, rootID domain.RootID) {
	t.Helper()
	s.Do(http.MethodPatch, "/api/v1/admin/roots/"+string(rootID), map[string]any{
		"filenameTags": true,
	}).mustStatus(t, http.StatusNoContent, "enable filename tags")
}

// syncFilenames 触发一次同步并返回报告。
func (s *session) syncFilenames(t *testing.T, rootID domain.RootID, apply bool) domain.FilenameSyncReport {
	t.Helper()
	var report domain.FilenameSyncReport
	s.Do(http.MethodPost, "/api/v1/admin/roots/"+string(rootID)+"/filename-sync", map[string]any{
		"apply": apply,
	}).mustStatus(t, http.StatusOK, "filename sync").Decode(t, &report)
	return report
}

// approveAll 逐个批准待审模型（文件名同步的"标签→文件名"方向需要对已发布模型做 PATCH）。
func (e *env) approvePending(t *testing.T, s *session, rating domain.TagID) {
	t.Helper()
	var items []domain.ReviewItem
	s.GetJSON("/api/v1/admin/reviews", &items).mustStatus(t, http.StatusOK, "reviews")
	for _, item := range items {
		e.approveReview(t, s, item, rating)
	}
}

// TestFilenameTagsScanThenRename 覆盖用户描述的两条完整链路：
//  1. 扫描文件名 → 自动补标签（已有的不重复加）；
//  2. 给模型加标签 → 自动重命名源文件（并保留/规范化词元顺序）。
func TestFilenameTagsScanThenRename(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	// 目录包：bb_aa（故意乱序，验证会规范化为 aa_bb）
	writePlainModelDir(t, filepath.Join(root, "bb_aa"))
	// ZIP 包：cc_dd.zip
	tmpDir := t.TempDir()
	writePlainModelDir(t, filepath.Join(tmpDir, "pkg"))
	writeZipFromDir(t, filepath.Join(tmpDir, "pkg"), filepath.Join(root, "cc_dd.zip"))
	// .ysm 容器：ee_ff.ysm（只有魔数，index-only —— 标签同步不依赖解码）
	if err := os.WriteFile(filepath.Join(root, "ee_ff.ysm"), []byte{'Y', 'S', 'M', '3', 0x00, 0xAA}, 0o644); err != nil {
		t.Fatalf("write ysm: %v", err)
	}

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)
	e.enableFilenameTags(t, admin, created.ID)

	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("scan job state=%s", state)
	}
	// 等 ingest 建出三个模型
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 3
	}) {
		t.Fatal("ingest 未产出 3 个模型")
	}
	e.approvePending(t, admin, rating)

	// --- 1) 预演：不写库、不动文件 ---
	dry := admin.syncFilenames(t, created.ID, false)
	if dry.Apply {
		t.Fatal("预演报告不应标记 apply")
	}
	if dry.Tagged == 0 {
		t.Fatalf("预演应报告将补标签，实际 %+v", dry)
	}
	if _, err := os.Stat(filepath.Join(root, "bb_aa")); err != nil {
		t.Fatalf("预演不应改文件：%v", err)
	}
	var tagsBefore []domain.Tag
	admin.GetJSON("/api/v1/admin/tags?type=custom", &tagsBefore).mustStatus(t, http.StatusOK, "tags")
	if len(tagsBefore) != 0 {
		t.Fatalf("预演不应创建标签，实际 %d 个", len(tagsBefore))
	}

	// --- 2) 应用：补标签 + 规范化文件名（bb_aa → aa_bb）---
	applied := admin.syncFilenames(t, created.ID, true)
	if applied.Tagged == 0 || applied.Renamed == 0 {
		t.Fatalf("应用后应补标签并改名，实际 %+v", applied)
	}
	// bb_aa 目录应被规范化为 aa_bb（词元升序）
	if _, err := os.Stat(filepath.Join(root, "aa_bb")); err != nil {
		t.Fatalf("期望目录改名为 aa_bb：%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "bb_aa")); !os.IsNotExist(err) {
		t.Fatalf("旧目录仍存在（应已改名）")
	}
	// 标签应已创建：aa、bb、cc、dd、ee、ff
	var custom []domain.Tag
	admin.GetJSON("/api/v1/admin/tags?type=custom", &custom).mustStatus(t, http.StatusOK, "custom tags")
	names := map[string]bool{}
	for _, tg := range custom {
		names[tg.Name] = true
	}
	for _, want := range []string{"aa", "bb", "cc", "dd", "ee", "ff"} {
		if !names[want] {
			t.Fatalf("缺少标签 %q（现有 %v）", want, names)
		}
	}

	// --- 3) 幂等：再跑一次不应有任何改动 ---
	again := admin.syncFilenames(t, created.ID, true)
	if again.Tagged != 0 || again.Renamed != 0 {
		t.Fatalf("二次同步应无改动，实际 tagged=%d renamed=%d", again.Tagged, again.Renamed)
	}

	// --- 4) 反向：给 aa_bb 的模型加标签 cc → 文件改名为 aa_bb_cc ---
	var page struct {
		Items []domain.ModelSummary `json:"items"`
	}
	admin.GetJSON("/api/v1/models?limit=50", &page).mustStatus(t, http.StatusOK, "list models")
	var targetModel domain.ModelSummary
	for _, it := range page.Items {
		if it.DisplayName == "aa_bb" {
			targetModel = it
		}
	}
	if targetModel.ID == "" {
		t.Fatalf("找不到 aa_bb 模型（现有 %v）", displayNames(page.Items))
	}
	ccID := tagIDByCanonical(t, admin, "cc")

	admin.DoH(http.MethodPatch, "/api/v1/models/"+string(targetModel.ID), map[string]any{
		"addTags": []string{string(ccID)},
	}, map[string]string{"If-Match": `"m-` + string(targetModel.ID) + `-` + itoa(targetModel.RowVersion) + `"`}).
		mustStatus(t, http.StatusOK, "patch add cc")

	// 文件应改名为 aa_bb_cc（目录）
	if _, err := os.Stat(filepath.Join(root, "aa_bb_cc")); err != nil {
		t.Fatalf("期望目录改名为 aa_bb_cc：%v（现有：%v）", err, listDir(t, root))
	}
	// 显示名跟随文件名
	var detail domain.ModelDetail
	admin.GetJSON("/api/v1/models/"+string(targetModel.ID), &detail).mustStatus(t, http.StatusOK, "detail")
	if detail.DisplayName != "aa_bb_cc" {
		t.Fatalf("displayName=%q want aa_bb_cc", detail.DisplayName)
	}
	// 审计应记录改名
	if n := countRows(t, e, "SELECT COUNT(*) FROM audit_events WHERE action='source.rename'"); n == 0 {
		t.Fatal("缺少 source.rename 审计")
	}

	// --- 5) 反向移除：去掉 cc → 文件改回 aa_bb ---
	var detail2 domain.ModelDetail
	admin.GetJSON("/api/v1/models/"+string(targetModel.ID), &detail2)
	admin.DoH(http.MethodPatch, "/api/v1/models/"+string(targetModel.ID), map[string]any{
		"removeTags": []string{string(ccID)},
	}, map[string]string{"If-Match": `"m-` + string(targetModel.ID) + `-` + itoa(detail2.RowVersion) + `"`}).
		mustStatus(t, http.StatusOK, "patch remove cc")
	if _, err := os.Stat(filepath.Join(root, "aa_bb")); err != nil {
		t.Fatalf("移除标签后期望改回 aa_bb：%v（现有：%v）", err, listDir(t, root))
	}
}

// TestFilenameTagsDisabledByDefault 确认默认关闭：不发 PATCH 时不改文件、报告 DISABLED。
func TestFilenameTagsDisabledByDefault(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	writePlainModelDir(t, filepath.Join(root, "aa_bb"))

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "root").Decode(t, &created)
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	e.waitForJob(admin, string(accepted.JobID))
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 1
	}) {
		t.Fatal("ingest 未产出模型")
	}
	e.approvePending(t, admin, rating)

	report := admin.syncFilenames(t, created.ID, true)
	if report.Scanned != 0 || report.Renamed != 0 {
		t.Fatalf("未开启同步时不应处理任何来源：%+v", report)
	}
	found := false
	for _, d := range report.Diagnostics {
		if d.Code == string(domain.FilenameSyncDisabled) {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺少 DISABLED 诊断：%+v", report.Diagnostics)
	}
	if _, err := os.Stat(filepath.Join(root, "aa_bb")); err != nil {
		t.Fatalf("未开启同步却改了文件：%v", err)
	}
}

// TestFilenameTagsTargetExistsIsReported 目标名已存在时拒绝覆盖并如实报告。
func TestFilenameTagsTargetExistsIsReported(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	writePlainModelDir(t, filepath.Join(root, "aa_bb"))
	// 预先占用目标名 aa_bb_cc
	writePlainModelDir(t, filepath.Join(root, "aa_bb_cc"))

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "root").Decode(t, &created)
	e.enableFilenameTags(t, admin, created.ID)
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	e.waitForJob(admin, string(accepted.JobID))
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 2
	}) {
		t.Fatal("ingest 未产出 2 个模型")
	}
	e.approvePending(t, admin, rating)

	var page struct {
		Items []domain.ModelSummary `json:"items"`
	}
	admin.GetJSON("/api/v1/models?limit=50", &page)
	var m domain.ModelSummary
	for _, it := range page.Items {
		if it.DisplayName == "aa_bb" {
			m = it
		}
	}
	if m.ID == "" {
		t.Fatalf("找不到 aa_bb 模型（现有 %v）", displayNames(page.Items))
	}
	// 先跑一次同步：把 aa / bb / cc 这些 custom 标签创建出来。
	admin.syncFilenames(t, created.ID, true)
	ccID := tagIDByCanonical(t, admin, "cc")
	// 同步会推进 row_version，重新读一次再发 PATCH。
	var fresh domain.ModelDetail
	admin.GetJSON("/api/v1/models/"+string(m.ID), &fresh).mustStatus(t, http.StatusOK, "reload model")
	// 加 cc 会把 aa_bb 变成 aa_bb_cc，但该名字已被另一个目录占用 → 应拒绝并回滚
	admin.DoH(http.MethodPatch, "/api/v1/models/"+string(m.ID), map[string]any{
		"addTags": []string{string(ccID)},
	}, map[string]string{"If-Match": `"m-` + string(m.ID) + `-` + itoa(fresh.RowVersion) + `"`}).
		mustStatus(t, http.StatusOK, "patch add cc")

	if _, err := os.Stat(filepath.Join(root, "aa_bb")); err != nil {
		t.Fatalf("冲突时不应改名：%v（现有：%v）", err, listDir(t, root))
	}
	// 报告里应能查到 TARGET_EXISTS（整根同步预演即可复核）
	report := admin.syncFilenames(t, created.ID, false)
	foundConflict := false
	for _, entry := range report.Entries {
		if entry.Reason == domain.FilenameSyncTargetExists {
			foundConflict = true
		}
	}
	if !foundConflict {
		// 预演不会改文件，冲突在真正 apply 时才暴露；这里用 apply 再确认一次。
		applied := admin.syncFilenames(t, created.ID, true)
		for _, entry := range applied.Entries {
			if entry.Reason == domain.FilenameSyncTargetExists {
				foundConflict = true
			}
		}
	}
	if !foundConflict {
		t.Fatalf("应报告 TARGET_EXISTS：%+v", report.Entries)
	}
}

// tagIDByCanonical 按标签名查 ID。
func tagIDByCanonical(t *testing.T, s *session, name string) domain.TagID {
	t.Helper()
	var tags []domain.Tag
	s.GetJSON("/api/v1/admin/tags?type=custom", &tags).mustStatus(t, http.StatusOK, "tags")
	for _, tg := range tags {
		if tg.Name == name || tg.Canonical == name {
			return tg.ID
		}
	}
	t.Fatalf("找不到标签 %q（现有 %d 个）", name, len(tags))
	return ""
}

func displayNames(items []domain.ModelSummary) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.DisplayName)
	}
	return out
}

// listDir 列出目录内容（失败信息用）。
func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{"<err: " + err.Error() + ">"}
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
