package acceptance

// 受控原包下载（设计稿 §6，ADR 0003 Task 8）的验收用例。
//
// 这一组用例只走真实的 HTTP + 真实的 SQLite/MariaDB 适配器与真实文件系统：
// 路径守卫、临时 zip 的清理、字节一致性都是「实现细节一旦走样就立刻看得见」的断言，
// 用假件替不掉。
//
// 每条守卫独立成断言（顺序也要能被观察到）：
// 不可见 404 → 未发布 409 → 来源非 active 409 → 全局开关 403 → 根开关 403 →
// 路径守卫 404 → 大小上限 413。

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// newDownloadEnv 组装一个显式声明了下载开关的完整服务。
//
// 为什么不复用 harness_test.newEnv：全局开关是部署期参数（wire.Options），
// 既有用例都跑在「默认关闭」下；共用一份就会迫使它们也去声明开关，
// 反而让「默认关闭」这条断言失去独立的落点。默认关闭本身由
// TestPackageDownloadDisabledByDefaultReturns403 用 newEnv 覆盖。
func newDownloadEnv(t *testing.T, allow bool, maxBytes int64) *env {
	t.Helper()
	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := testdb.Create(t)
	rt, err := wire.Build(wire.Options{
		DSN:                  dsn,
		DataDir:              dataDir,
		Logger:               logger,
		AllowPackageDownload: allow,
		PackageMaxBytes:      maxBytes,
	})
	if err != nil {
		t.Fatalf("wire.Build: %v", err)
	}
	t.Cleanup(func() { _ = rt.DB.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = rt.RunJobLoop(ctx, "test") }()

	mux := http.NewServeMux()
	mux.Handle("/api/v1/", httpapi.New(rt.App, httpapi.Config{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &env{t: t, rt: rt, srv: srv, dataDir: dataDir, dsn: dsn}
}

// seedPackageModel 直接写库构造一个「来源指向真实磁盘路径」的模型。
//
// 为什么绕过扫描 + 审核链路：下载守卫要精确命中状态组合（未发布、来源 missing、
// 根开关关闭、rel_path 穿越），这些组合在扫描链路里要么产不出来、要么要跑两次对账。
// 真实链路的字节一致性由单文件/目录用例保证——它们读的就是同一份磁盘内容。
func (e *env) seedPackageModel(t *testing.T, rootPath, relPath string, kind domain.FileKind, publish bool) (domain.ModelID, domain.SourceID) {
	t.Helper()
	ctx := context.Background()
	now := domain.Time(nowUTC())
	ids := app.RandomIDGen{}
	rootID := domain.RootID(ids.NewID(app.PrefixRoot))
	srcID := domain.SourceID(ids.NewID(app.PrefixSource))
	modelID := domain.ModelID(ids.NewID(app.PrefixModel))
	revID := domain.RevisionID(ids.NewID(app.PrefixRevision))
	name := strings.TrimSuffix(filepath.Base(relPath), filepath.Ext(relPath))

	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{
			ID: rootID, Path: rootPath, Label: "pkg",
			Enabled: true, DownloadEnabled: true, CreatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: srcID, RootID: rootID, RelPath: relPath, FileKind: kind,
			Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: modelID, SourceID: srcID, DisplayName: name, State: domain.ModelPendingReview,
			RowVersion: 1, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID: revID, ModelID: modelID, Generation: 1,
				Capability: domain.CapabilitySet{
					Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable,
				},
				CreatedAt: now,
			},
			InputDigest: "digest-" + string(modelID),
		}); err != nil {
			return err
		}
		if !publish {
			return nil
		}
		return tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, now)
	}); err != nil {
		t.Fatalf("seed package model %s: %v", relPath, err)
	}
	return modelID, srcID
}

// writeFiles 在 dir 下写入 name→content（自动建子目录）。
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		abs := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", abs, err)
		}
		if err := os.WriteFile(abs, []byte(files[name]), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// tmpDir 返回本环境用于打包的临时目录（<data-dir>/tmp）。
func (e *env) tmpDir() string { return filepath.Join(e.dataDir, "tmp") }

// assertTmpEmpty 断言打包临时目录没有残留（下载结束/失败后都必须干净）。
func (e *env) assertTmpEmpty(t *testing.T, why string) {
	t.Helper()
	ok := waitUntil(func() bool {
		entries, err := os.ReadDir(e.tmpDir())
		return err == nil && len(entries) == 0
	})
	if !ok {
		entries, _ := os.ReadDir(e.tmpDir())
		names := make([]string, 0, len(entries))
		for _, en := range entries {
			names = append(names, en.Name())
		}
		t.Fatalf("%s: 临时目录仍有残留 %v", why, names)
	}
}

// apiErrorCode 解析统一错误体里的稳定码。
func apiErrorCode(t *testing.T, r resp) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatalf("decode error body %q: %v", truncate(r.Body), err)
	}
	return body.Code
}

// apiErrorMessage 取统一错误体的 message（用于断言"文案属于哪一类失败"）。
func apiErrorMessage(t *testing.T, r resp) string {
	t.Helper()
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatalf("decode error body %q: %v", truncate(r.Body), err)
	}
	return body.Message
}

// auditDetails 返回某动作的全部审计 detail（按插入顺序）。
//
// 用独立只读连接查：WAL 允许并发读，不会占用服务自身的单写连接。
func (e *env) auditDetails(t *testing.T, action string) []string {
	t.Helper()
	db, err := sql.Open("mysql", e.dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT detail FROM audit_events WHERE action = ? ORDER BY at", action)
	if err != nil {
		t.Fatalf("query audit %s: %v", action, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			t.Fatalf("scan detail: %v", err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit rows: %v", err)
	}
	return out
}

// TestPackageDownloadDisabledByDefaultReturns403 是「默认关闭」的第一条断言：
// 不配置 YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD 时，即使版本已发布、来源 active、根开关开着，
// 也必须 403 DOWNLOAD_DISABLED，并且响应体不得泄露源路径（错误信息不能变成探测器）。
func TestPackageDownloadDisabledByDefaultReturns403(t *testing.T) {
	// 固定宿主环境：宿主若导出 YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD=1，这条用例会假绿/假红。
	// （wire.Build 会读环境变量，t.Setenv 让"默认关闭"只取决于本用例。）
	t.Setenv("YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD", "")
	t.Setenv("YSMCLOSET_PACKAGE_MAX_BYTES", "")
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "plain_model"), map[string]string{
		"geometry.json": `{"format_version":"1.12.0"}`,
		"texture.png":   "PNGDATA",
	})
	modelID, _ := e.seedPackageModel(t, root, "plain_model", domain.FileDir, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusForbidden, "默认关闭")
	if code := apiErrorCode(t, r); code != "DOWNLOAD_DISABLED" {
		t.Fatalf("code=%q want DOWNLOAD_DISABLED (body=%s)", code, truncate(r.Body))
	}
	if strings.Contains(string(r.Body), root) {
		t.Fatalf("403 响应体泄露了源路径 %q：%s", root, truncate(r.Body))
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("关闭时不应返回二进制流，Content-Type=%q", ct)
	}
}

// TestPackageDownloadSingleFileBytesAndAudit 覆盖「单文件直传」：
// 200 + 字节与源文件完全一致 + 全套安全响应头 + 审计 model.package_download。
func TestPackageDownloadSingleFileBytesAndAudit(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	payload := bytes.Repeat([]byte("ysm-package-bytes\n"), 64)
	if err := os.WriteFile(filepath.Join(root, "model_a.zip"), payload, 0o644); err != nil {
		t.Fatalf("write zip: %v", err)
	}
	modelID, _ := e.seedPackageModel(t, root, "model_a.zip", domain.FileZip, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusOK, "下载单文件")

	if !bytes.Equal(r.Body, payload) {
		t.Fatalf("字节不一致：got %d bytes want %d", len(r.Body), len(payload))
	}
	assertDownloadHeaders(t, r, "model_a.zip", int64(len(payload)))

	details := e.auditDetails(t, "model.package_download")
	if len(details) != 1 {
		t.Fatalf("model.package_download 审计 %d 条，want 1（%v）", len(details), details)
	}
	if !strings.HasPrefix(details[0], "version=") || !strings.Contains(details[0], "bytes="+strconv.Itoa(len(payload))) {
		t.Fatalf("审计 detail=%q 需含 version=<label> 与 bytes=%d", details[0], len(payload))
	}
	e.assertTmpEmpty(t, "单文件下载")
}

// TestPackageDownloadDirectoryZipsRelativePaths 覆盖「目录现场打 zip」：
// 条目必须是纯相对路径（不含根路径、不含 ..），解开后字节与磁盘一致，临时文件被清理。
func TestPackageDownloadDirectoryZipsRelativePaths(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	files := map[string]string{
		"geometry.json":      `{"format_version":"1.12.0","bones":[]}`,
		"textures/body.png":  "PNG-BODY",
		"textures/子目录/a.txt": "nested",
	}
	writeFiles(t, filepath.Join(root, "plain_model"), files)
	modelID, _ := e.seedPackageModel(t, root, "plain_model", domain.FileDir, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusOK, "下载目录包")
	assertDownloadHeaders(t, r, "plain_model.zip", int64(len(r.Body)))

	zr, err := zip.NewReader(bytes.NewReader(r.Body), int64(len(r.Body)))
	if err != nil {
		t.Fatalf("返回体不是可解开的 zip：%v", err)
	}
	var names []string
	got := map[string][]byte{}
	for _, f := range zr.File {
		names = append(names, f.Name)
		if strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "..") || filepath.IsAbs(f.Name) {
			t.Fatalf("zip 条目 %q 泄露了绝对/上级路径", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open entry %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read entry %s: %v", f.Name, err)
		}
		got[f.Name] = data
	}
	sort.Strings(names)
	// 目录条目也进 zip（保留空目录），但一律是相对路径。
	want := []string{
		"plain_model/geometry.json",
		"plain_model/textures/",
		"plain_model/textures/body.png",
		"plain_model/textures/子目录/",
		"plain_model/textures/子目录/a.txt",
	}
	if len(names) != len(want) {
		t.Fatalf("zip 条目=%v want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("zip 条目=%v want %v（顺序稳定才便于复现与比对）", names, want)
		}
	}
	for name, content := range files {
		key := "plain_model/" + name
		if !bytes.Equal(got[key], []byte(content)) {
			t.Fatalf("条目 %q 内容=%q want %q", key, got[key], content)
		}
	}
	e.assertTmpEmpty(t, "目录包下载")
}

// TestPackageDownloadInvisibleReturns404 断言「不可见 = 不存在」：
// 受限标签挡住主体时与随机 ID 一样给 404，不能通过错误码区分。
func TestPackageDownloadInvisibleReturns404(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	ga := e.seedGroup("group-a")
	tagA := e.seedTag("restricted-a", domain.TagCustom)
	e.setPolicy(tagA, ga)
	modelA := e.seedModel("only-a", tagA)
	e.seedUser("nogroup", "nogroup-password-123", domain.RoleViewer)
	viewer := e.login("nogroup", "nogroup-password-123")

	viewer.Do(http.MethodGet, "/api/v1/models/"+string(modelA)+"/package", nil).
		mustStatus(t, http.StatusNotFound, "不可见版本")
	viewer.Do(http.MethodGet, "/api/v1/models/mdl_does_not_exist/package", nil).
		mustStatus(t, http.StatusNotFound, "不存在的版本")
}

// 下面两条用例锁定「未发布 / 来源 missing 不可下载」这条语义，但它们拿到的是 404
// 而不是设计稿 §5.3 写的 409 SOURCE_UNAVAILABLE —— 这是**已知契约偏移**，原因在实现侧：
//
//	可见性谓词（mariadb/sqlite 的 visibleClause）= m.state='published' AND s.status='active' AND ACL，
//	即"可见"本身已经包含"已发布 + 来源 active"。于是未发布/来源 missing 的版本
//	在下载端点与"不存在"完全同形（404），409 分支在真实适配器上不可达。
//
// 为什么不为了凑出 409 而在下载端另判一次发布状态：
//
//	可见性判定必须只有一个实现点（设计稿 §4.2、ports.go 的 ModelRepo 注释）。
//	要让"未发布"先于"不可见"报出来，就得在 ACL 之前暴露"这个 ID 是个未发布模型"，
//	等于给任何登录用户一个探测待审模型的侧信道——比少一个 409 危险得多。
//
// 用例层的守卫顺序（含 409 分支）由 internal/app/download_test.go 用 ACL-only 的
// 假件逐条锁定；HTTP 侧"根级不允许"统一是 403 DOWNLOAD_DISABLED
// （见 TestPackageDownloadRootDisabledReturns403 / TestPackageDownloadRootSwitchReturns403）。
// 详见任务报告「与 brief/裁决的偏差」。

// TestPackageDownloadUnpublishedReturns404 断言未发布版本不可下载（当前语义：404）。
func TestPackageDownloadUnpublishedReturns404(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "pending_model"), map[string]string{"geometry.json": "{}"})
	modelID, _ := e.seedPackageModel(t, root, "pending_model", domain.FileDir, false)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusNotFound, "未发布版本")
	if code := apiErrorCode(t, r); code != "NOT_FOUND" {
		t.Fatalf("code=%q want NOT_FOUND（不可见=不存在，不泄露评审阶段）", code)
	}
}

// TestPackageDownloadSourceMissingReturns404 断言来源 missing 的版本不可下载（当前语义：404）。
func TestPackageDownloadSourceMissingReturns404(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "gone_model"), map[string]string{"geometry.json": "{}"})
	modelID, srcID := e.seedPackageModel(t, root, "gone_model", domain.FileDir, true)
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().SetStatus(ctx, srcID, domain.SourceMissing, domain.Time(nowUTC()))
	}); err != nil {
		t.Fatalf("mark source missing: %v", err)
	}

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusNotFound, "来源 missing")
	if code := apiErrorCode(t, r); code != "NOT_FOUND" {
		t.Fatalf("code=%q want NOT_FOUND", code)
	}
}

// TestPackageDownloadRootDisabledReturns403：版本已发布、来源 active（因此可见），
// 但所在的根被整体停用 → 403 DOWNLOAD_DISABLED。
//
// 裁决（fix round 1）：根级的两道"不允许"（根停用、根下载开关关闭）与全局开关同码，
// 都是 403 DOWNLOAD_DISABLED——语义是"这里不提供下载"，而不是"资源状态冲突"。
// 409 SOURCE_UNAVAILABLE 只留给"可见但源的状态不允许"（用例层守卫，HTTP 侧因可见性
// 谓词折叠而表现为 404，见上面的说明）。
func TestPackageDownloadRootDisabledReturns403(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "disabled_root"), map[string]string{"geometry.json": "{}"})
	modelID, _ := e.seedPackageModel(t, root, "disabled_root", domain.FileDir, true)

	var roots []domain.Root
	admin.GetJSON("/api/v1/admin/roots", &roots).mustStatus(t, http.StatusOK, "roots")
	if len(roots) != 1 {
		t.Fatalf("roots=%d want 1", len(roots))
	}
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().SetEnabled(ctx, roots[0].ID, false)
	}); err != nil {
		t.Fatalf("disable root: %v", err)
	}

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusForbidden, "根已停用")
	if code := apiErrorCode(t, r); code != "DOWNLOAD_DISABLED" {
		t.Fatalf("code=%q want DOWNLOAD_DISABLED（根级不允许与全局开关同码）", code)
	}
}

// TestPackageDownloadRootSwitchReturns403 断言第二道收紧（roots.download_enabled）：
// 全局开着、根关闭 → 403 DOWNLOAD_DISABLED；把根重新打开后同一请求变 200。
func TestPackageDownloadRootSwitchReturns403(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "root_switch"), map[string]string{"geometry.json": "{}"})
	modelID, _ := e.seedPackageModel(t, root, "root_switch", domain.FileDir, true)

	var roots []domain.Root
	admin.GetJSON("/api/v1/admin/roots", &roots).mustStatus(t, http.StatusOK, "roots")
	if len(roots) != 1 {
		t.Fatalf("roots=%d want 1", len(roots))
	}
	rootID := roots[0].ID

	admin.Do(http.MethodPatch, "/api/v1/admin/roots/"+string(rootID), map[string]any{
		"downloadEnabled": false,
	}).mustStatus(t, http.StatusNoContent, "关闭根下载")

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusForbidden, "根开关关闭")
	if code := apiErrorCode(t, r); code != "DOWNLOAD_DISABLED" {
		t.Fatalf("code=%q want DOWNLOAD_DISABLED", code)
	}

	admin.Do(http.MethodPatch, "/api/v1/admin/roots/"+string(rootID), map[string]any{
		"downloadEnabled": true,
	}).mustStatus(t, http.StatusNoContent, "打开根下载")
	admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil).
		mustStatus(t, http.StatusOK, "根开关重新打开")
}

// TestPackageDownloadPathGuardsReturns404 覆盖路径守卫：符号链接、穿越 rel_path、
// 不存在的目标、以及打包途中发现的嵌套符号链接（必须中止并清理临时文件）。
func TestPackageDownloadPathGuardsReturns404(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	t.Run("target symlink outside root", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		writeFiles(t, outside, map[string]string{"secret.txt": "TOP-SECRET"})
		if err := os.MkdirAll(filepath.Join(root, "linked_model"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		modelID, _ := e.seedPackageModel(t, root, "linked_model", domain.FileDir, true)
		// 扫描后目录被换成指向根外的符号链接：下载必须拒绝，而不是跟随。
		if err := os.Remove(filepath.Join(root, "linked_model")); err != nil {
			t.Fatalf("rm dir: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "linked_model")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
		r.mustStatus(t, http.StatusNotFound, "符号链接目标")
		if bytes.Contains(r.Body, []byte("TOP-SECRET")) {
			t.Fatal("响应体泄露了根外文件内容")
		}
	})

	t.Run("rel path traversal", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "root")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		writeFiles(t, parent, map[string]string{"escape.txt": "TOP-SECRET"})
		// 直接写库塞进穿越 rel_path：数据库不是路径守卫的信任边界。
		modelID, _ := e.seedPackageModel(t, root, "../escape.txt", domain.FileZip, true)
		r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
		r.mustStatus(t, http.StatusNotFound, "穿越 rel_path")
		if bytes.Contains(r.Body, []byte("TOP-SECRET")) {
			t.Fatal("响应体泄露了根外文件内容")
		}
	})

	t.Run("missing target", func(t *testing.T) {
		root := t.TempDir()
		modelID, _ := e.seedPackageModel(t, root, "gone", domain.FileDir, true)
		admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil).
			mustStatus(t, http.StatusNotFound, "目标已消失")
	})

	t.Run("nested symlink aborts pack", func(t *testing.T) {
		root := t.TempDir()
		pkg := filepath.Join(root, "nested_link")
		writeFiles(t, pkg, map[string]string{"a.json": "{}", "z.json": "{}"})
		outside := t.TempDir()
		writeFiles(t, outside, map[string]string{"secret.txt": "TOP-SECRET"})
		// 名字排在后（z- 开头）：保证 a.json 已经写进 zip 后才发现链接，
		// 这样"中途失败也要删临时文件"这条路径被真实走到。
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(pkg, "z-link.png")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		modelID, _ := e.seedPackageModel(t, root, "nested_link", domain.FileDir, true)
		r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
		r.mustStatus(t, http.StatusNotFound, "包内符号链接")
		if bytes.Contains(r.Body, []byte("TOP-SECRET")) {
			t.Fatal("响应体泄露了根外文件内容")
		}
		e.assertTmpEmpty(t, "打包中止后")
	})
}

// TestPackageDownloadTooLargeReturns413 覆盖大小上限：单文件与目录估算都在
// 打开响应流**之前**返回 413，并且不留下临时文件。
func TestPackageDownloadTooLargeReturns413(t *testing.T) {
	e := newDownloadEnv(t, true, 64)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	big := strings.Repeat("x", 4096)
	if err := os.WriteFile(filepath.Join(root, "big.zip"), []byte(big), 0o644); err != nil {
		t.Fatalf("write big zip: %v", err)
	}
	fileModel, _ := e.seedPackageModel(t, root, "big.zip", domain.FileZip, true)

	// 每个根路径只能有一条 roots 记录（uk_roots_path），目录用例另起一个根。
	dirRoot := t.TempDir()
	writeFiles(t, filepath.Join(dirRoot, "big_dir"), map[string]string{"a.json": big})
	dirModel, _ := e.seedPackageModel(t, dirRoot, "big_dir", domain.FileDir, true)

	for name, modelID := range map[string]domain.ModelID{"single file": fileModel, "directory": dirModel} {
		r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
		r.mustStatus(t, http.StatusRequestEntityTooLarge, name)
		if code := apiErrorCode(t, r); code != "PAYLOAD_TOO_LARGE" {
			t.Fatalf("%s: code=%q want PAYLOAD_TOO_LARGE", name, code)
		}
		// 文案必须是"产物过大"，不是"请求体过大"：两者处置完全不同
		// （换版本/调上限 vs 分页/缩小请求）。
		if msg := apiErrorMessage(t, r); !strings.Contains(msg, "package") || strings.Contains(strings.ToLower(msg), "request body") {
			t.Fatalf("%s: message=%q 需为下载专用文案（package exceeds …）", name, msg)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s: 413 之前不应开始发送二进制流，Content-Type=%q", name, ct)
		}
	}
	e.assertTmpEmpty(t, "超限拒绝后")
}

// TestPackageDownloadManyEmptyFilesRespectsLimit 是 I1 的 HTTP 级回归：
// 400 个 0 字节文件 + 1 KiB 上限。修复前净内容估算为 0 B，交付 49,222 B（48× 上限）；
// 修复后估算计入每条目结构开销，直接 413 且不落临时文件。
func TestPackageDownloadManyEmptyFilesRespectsLimit(t *testing.T) {
	e := newDownloadEnv(t, true, 1024)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	pkg := filepath.Join(root, "empty_files")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 400; i++ {
		if err := os.WriteFile(filepath.Join(pkg, "e"+itoa(int64(i))), nil, 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	modelID, _ := e.seedPackageModel(t, root, "empty_files", domain.FileDir, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusRequestEntityTooLarge, "0 字节文件堆")
	if code := apiErrorCode(t, r); code != "PAYLOAD_TOO_LARGE" {
		t.Fatalf("code=%q want PAYLOAD_TOO_LARGE", code)
	}
	if len(r.Body) > 4096 {
		t.Fatalf("返回体 %d 字节：看形状是交付了包而不是错误体", len(r.Body))
	}
	e.assertTmpEmpty(t, "0 字节文件堆拒绝后")
}

// TestPackageDownloadHeadIsRejected 断言 HEAD 被显式拒绝（405 + Allow: GET）。
//
// 历史：HEAD 曾经"放行但不写审计"——因为 Go 1.22+ 的 GET 路由同时匹配 HEAD，
// 它会**完整打包**（大目录 = 数十秒 CPU + 一份临时 zip，随后响应体被丢弃），
// 却刻意跳过 model.package_download 审计。两者合起来就是"零痕迹地反复消耗
// CPU/临时盘"，事后无法追责。现在 HEAD 不走打包路径，也不写审计；GET 照常写。
func TestPackageDownloadHeadIsRejected(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	payload := []byte("head-probe-payload")
	if err := os.WriteFile(filepath.Join(root, "probe.zip"), payload, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	modelID, _ := e.seedPackageModel(t, root, "probe.zip", domain.FileZip, true)
	path := "/api/v1/models/" + string(modelID) + "/package"

	head := admin.Do(http.MethodHead, path, nil)
	head.mustStatus(t, http.StatusMethodNotAllowed, "HEAD 应被拒绝")
	if allow := head.Header.Get("Allow"); allow != http.MethodGet {
		t.Fatalf("Allow=%q want GET", allow)
	}
	// 注意：HEAD 的响应体按 HTTP 语义被丢弃（net/http 不发 body），所以这里只能断言
	// 状态码与 Allow 头——想看 METHOD_NOT_ALLOWED 的 JSON 形状请用 GET/POST 打同一路径。
	// 被拒绝的请求不该碰审计，也不该留下临时 zip。
	if details := e.auditDetails(t, "model.package_download"); len(details) != 0 {
		t.Fatalf("HEAD 不应写下载审计，实际 %v", details)
	}
	e.assertTmpEmpty(t, "HEAD 拒绝后")

	get := admin.Do(http.MethodGet, path, nil)
	get.mustStatus(t, http.StatusOK, "GET 取件")
	if details := e.auditDetails(t, "model.package_download"); len(details) != 1 {
		t.Fatalf("GET 应写一条下载审计，实际 %v", details)
	}
}

// TestPackageDownloadChineseFilenameRFC6266 断言中文模型名的附件头：
// ASCII 兜底 + filename*=UTF-8”（curl -OJ 才会落成 "中文模型.zip" 而不是 %E4%B8%AD…）。
func TestPackageDownloadChineseFilenameRFC6266(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	const name = "中文模型"
	writeFiles(t, filepath.Join(root, name), map[string]string{"geometry.json": `{"x":1}`})
	modelID, _ := e.seedPackageModel(t, root, name, domain.FileDir, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusOK, "中文包名下载")

	want := `attachment; filename="____.zip"; filename*=UTF-8''%E4%B8%AD%E6%96%87%E6%A8%A1%E5%9E%8B.zip`
	if got := r.Header.Get("Content-Disposition"); got != want {
		t.Fatalf("Content-Disposition=%q want %q", got, want)
	}
	// 仍然是可解开的 zip（条目名是相对路径，含中文原名）。
	if _, err := zip.NewReader(bytes.NewReader(r.Body), int64(len(r.Body))); err != nil {
		t.Fatalf("中文包名下载体不是可解开的 zip：%v", err)
	}
}

// TestPackageDownloadCancelledContextLeavesNoTemp 断言打包可被 ctx 取消：
// 取消后立即返回错误，且不留下临时 zip（连接中断不会把 tmp 撑满）。
func TestPackageDownloadCancelledContextLeavesNoTemp(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	adminID := e.seedAdmin(t)

	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "cancel_model"), map[string]string{
		"a.json": "{}",
		"b.json": "{}",
	})
	modelID, _ := e.seedPackageModel(t, root, "cancel_model", domain.FileDir, true)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream, err := e.rt.App.OpenPackage(ctx, domain.Principal{UserID: adminID, Role: domain.RoleAdmin, Active: true}, modelID)
	if err == nil {
		if stream != nil {
			_ = stream.Reader.Close()
		}
		t.Fatal("已取消的 ctx 不应返回可用流")
	}
	if !isCancelled(err) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	e.assertTmpEmpty(t, "ctx 取消后")
}

// isCancelled 报告错误链里是否含 context.Canceled（仓储层可能先返回取消）。
func isCancelled(err error) bool { return errors.Is(err, context.Canceled) }

// assertDownloadHeaders 断言原包下载的全套响应头（缓存、类型嗅探、附件名、长度）。
func assertDownloadHeaders(t *testing.T, r resp, wantName string, wantSize int64) {
	t.Helper()
	if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type=%q want application/octet-stream", ct)
	}
	if cd := r.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment;") || !strings.Contains(cd, wantName) {
		t.Fatalf("Content-Disposition=%q 需为附件且含 %q", cd, wantName)
	}
	if cl := r.Header.Get("Content-Length"); cl != strconv.FormatInt(wantSize, 10) {
		t.Fatalf("Content-Length=%q want %d", cl, wantSize)
	}
	if v := r.Header.Get("X-Content-Type-Options"); v != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q want nosniff", v)
	}
	if v := r.Header.Get("Cache-Control"); v != "private, no-store" {
		t.Fatalf("Cache-Control=%q want %q", v, "private, no-store")
	}
}

// TestPackageDownloadTooManyEntries 断言条目数上限走**独立文案**：
// 413 PAYLOAD_TOO_LARGE 但消息是 "package has too many entries"——
// 调 YSMCLOSET_PACKAGE_MAX_BYTES 解决不了它，运维需要知道这是条目数（资源保护）问题。
func TestPackageDownloadTooManyEntries(t *testing.T) {
	e := newDownloadEnv(t, true, 0)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	pkg := filepath.Join(root, "many_entries")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 上限是 10000 条，写 10001 个空文件即可命中（净内容仍是 0）。
	for i := 0; i < 10001; i++ {
		name := "f" + itoa(int64(i))
		if err := os.WriteFile(filepath.Join(pkg, name), nil, 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	modelID, _ := e.seedPackageModel(t, root, "many_entries", domain.FileDir, true)

	r := admin.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/package", nil)
	r.mustStatus(t, http.StatusRequestEntityTooLarge, "条目数超限")
	if code := apiErrorCode(t, r); code != "PAYLOAD_TOO_LARGE" {
		t.Fatalf("code=%q want PAYLOAD_TOO_LARGE", code)
	}
	if msg := apiErrorMessage(t, r); !strings.Contains(msg, "too many entries") {
		t.Fatalf("message=%q want 条目数专用文案（package has too many entries）", msg)
	}
	e.assertTmpEmpty(t, "条目数超限拒绝后")
}
