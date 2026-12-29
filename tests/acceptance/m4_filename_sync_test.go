package acceptance

import (
	"archive/zip"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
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

// TestFilenameSyncPreservesVersionGroups 钉住"文件名同步不能吃掉版本组"。
//
// 事故形状（两个连锁）：
//   - attachFilenameTags 把**末尾版本词元**也当自定义标签建出来 ⇒ 自定义分面里出现
//     "1.0"/"1.9"/"1.10" 这类"标签"；
//   - 名称按标签排序重建时 ASCII "1.0" 排在 CJK 之前 ⇒ `模型_1.0.ysm` → `1.0_模型.ysm`，
//     而 modelversion.Parse 只认**末尾**版本词元 ⇒ 下次扫描解析不出组键 ⇒
//     同一模型的三版本被拆成三个独立模型（用户文件被改名且不可逆）。
//
// 断言四件事：文件名不变、没有版本号标签、仍然是一个组两个版本、重扫后依然是。
func TestFilenameSyncPreservesVersionGroups(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	for _, label := range []string{"1.0", "1.9"} {
		// 只有魔数的 .ysm（index-only）：文件名同步不依赖解码，版本分组只依赖文件名。
		if err := os.WriteFile(filepath.Join(root, "初音未来_"+label+".ysm"),
			[]byte{'Y', 'S', 'M', '3', 0x00, 0xAA}, 0o644); err != nil {
			t.Fatalf("write ysm: %v", err)
		}
	}

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)
	e.enableFilenameTags(t, admin, created.ID)

	scan := func(why string) {
		var accepted struct {
			JobID domain.JobID `json:"jobId"`
		}
		admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
			mustStatus(t, http.StatusAccepted, "scan "+why).Decode(t, &accepted)
		if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
			t.Fatalf("%s: scan job state=%s", why, state)
		}
	}
	scan("首次")
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 2
	}) {
		t.Fatal("ingest 未产出两个版本")
	}
	e.approvePending(t, admin, rating)

	// 前置：两个版本已经在同一个组里（否则后面的断言没有意义）。
	grouped := listModels(t, admin, "?limit=50")
	if len(grouped) != 1 || grouped[0].VersionCount != 2 {
		t.Fatalf("前置不成立：期望收敛成 1 条 / 2 个版本，实际 %v", fingerprints(grouped))
	}
	groupID := grouped[0].GroupKey

	// 1) 应用同步：文件名必须**不变**（版本词元固定留在末尾，且不建标签）。
	report := admin.syncFilenames(t, created.ID, true)
	if report.Renamed != 0 {
		t.Fatalf("版本命名的文件不该被改名，实际 renamed=%d（%+v）", report.Renamed, report)
	}
	for _, label := range []string{"1.0", "1.9"} {
		if _, err := os.Stat(filepath.Join(root, "初音未来_"+label+".ysm")); err != nil {
			t.Fatalf("文件名被改动：缺少 初音未来_%s.ysm（现有 %v）", label, listDir(t, root))
		}
	}
	var custom []domain.Tag
	admin.GetJSON("/api/v1/admin/tags?type=custom", &custom).mustStatus(t, http.StatusOK, "custom tags")
	for _, tg := range custom {
		if tg.Name == "1.0" || tg.Name == "1.9" {
			t.Fatalf("版本号被建成了自定义标签：%v（版本号是模型的版本，不是分类标签）", tg.Name)
		}
	}

	// 2) 重扫：版本组必须还在（这是"改名导致解析不出组键"的回归点）。
	scan("同步后")
	if !waitUntil(func() bool {
		items := listModels(t, admin, "?limit=50")
		return len(items) == 1 && items[0].VersionCount == 2
	}) {
		t.Fatalf("重扫后版本组解体：%v", fingerprints(listModels(t, admin, "?limit=50")))
	}
	if got := listModels(t, admin, "?limit=50")[0].GroupKey; got != groupID {
		t.Fatalf("重扫后组键变了：%q → %q（版本分组依赖稳定的组键）", groupID, got)
	}
}

// TestFilenameSyncTagWithSeparatorStaysOneToken 钉住"标签名里的 `_` 不会自我复制"。
//
// 事故形状：标签 `black_rock` 原样写进文件名（`aa_bb_black_rock.ysm`）→ 下次扫描按 `_`
// 切成 `black` + `rock` 两个词元 → 同步**再建出两个标签**、名字变成
// `black_black_rock_rock.ysm`。每跑一次多两个词元，是个自我复制的污染循环，
// 而报告项仍是 TAGGED/RENAMED（看不出异常）。
//
// 现行规则：词元的规范形式把分隔符也归一成 '-'，所以 `black_rock` 是一个词元
// `black-rock`，`Parse(Build(x))` 稳定。
func TestFilenameSyncTagWithSeparatorStaysOneToken(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	writePlainModelDir(t, filepath.Join(root, "aa_bb"))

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
	// ingest 是扫描之后另起的作业：先等它产出待审条目，否则 approvePending 会空转，
	// 模型停在 pending（对外不可见），后面的列表断言就会是空数组。
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 1
	}) {
		t.Fatal("ingest 未产出待审条目")
	}
	e.approvePending(t, admin, rating)

	// 先跑一次整根同步：**只有这一方向**会从文件名补出 aa / bb 两个标签。
	// （扫描本身不建标签；不做这一步的话，"标签 → 文件名"会把 aa_bb 也一起换掉，
	// 因为按 ADR 0002 名称就是 custom 标签集合。）
	first := admin.syncFilenames(t, created.ID, true)
	if first.Tagged == 0 {
		t.Fatalf("整根同步应当从文件名补出标签，实际 %+v", first)
	}

	// 建一个名字里带分隔符的标签，并打到模型上（会触发一次派生改名）。
	var tag domain.Tag
	admin.Do(http.MethodPost, "/api/v1/admin/tags", map[string]any{
		"type": "custom", "name": "black_rock",
	}).mustStatus(t, http.StatusCreated, "create tag").Decode(t, &tag)

	models := listModels(t, admin, "?limit=50")
	if len(models) != 1 {
		t.Fatalf("前置不成立：期望 1 个模型，实际 %v", fingerprints(models))
	}
	admin.DoH(http.MethodPatch, "/api/v1/models/"+string(models[0].ID), map[string]any{
		"addTags": []string{string(tag.ID)},
	}, map[string]string{"If-Match": `"m-` + string(models[0].ID) + `-` + itoa(models[0].RowVersion) + `"`}).
		mustStatus(t, http.StatusOK, "patch add tag")

	// 文件名必须只多**一个**词元，而且是 `black-rock`（不是 black 与 rock 两段）。
	want := "aa_bb_black-rock"
	if _, err := os.Stat(filepath.Join(root, want)); err != nil {
		t.Fatalf("期望目录改名为 %s：%v（现有 %v）", want, err, listDir(t, root))
	}

	// 再跑一次整根同步：必须完全没有改动，也不能冒出 black / rock 两个标签。
	again := admin.syncFilenames(t, created.ID, true)
	if again.Tagged != 0 || again.Renamed != 0 {
		t.Fatalf("二次同步应无改动，实际 tagged=%d renamed=%d（词元被劈开会表现为持续改名）",
			again.Tagged, again.Renamed)
	}
	var custom []domain.Tag
	admin.GetJSON("/api/v1/admin/tags?type=custom", &custom).mustStatus(t, http.StatusOK, "custom tags")
	names := map[string]bool{}
	for _, item := range custom {
		names[item.Name] = true
	}
	for _, bad := range []string{"black", "rock"} {
		if names[bad] {
			t.Fatalf("分隔符把标签劈成了 %q（现有 %v）", bad, names)
		}
	}
	if !names["black_rock"] {
		t.Fatalf("原标签丢了（现有 %v）", names)
	}
}
