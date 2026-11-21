package app

// 原包下载（设计稿 §6，Task 8）的守卫矩阵。
//
// 这里断言的是**用例层契约**：对任何满足 app.Store/Authorizer 端口的适配器都成立。
// 假件的 Detail 只做 ACL（fakeModels.Detail 不看发布状态与来源状态），因此
// 「未发布 → 409」「来源非 active → 409」这两条在真实适配器上被可见性折叠掉的分支，
// 在这里可以被逐条命中——这正是把它们放在用例层测试的理由：
// 真实适配器的 visibleClause 把"已发布 + 来源 active"算进了可见性，HTTP 侧只会看到 404
// （见 tests/acceptance/m5_download_test.go 的说明），但用例本身仍必须区分这两种状态。
//
// 每条失败都顺带断言"没有写审计"：失败的下载不留痕，成功的下载才该有
// model.package_download。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// downloadFixture 是一份"一切正常"的下载前提：可见、已发布、来源 active、
// 全局开关开、根开关开、根路径指向真实临时目录。各用例只破坏其中一项。
type downloadFixture struct {
	ta     *testApp
	dir    string
	model  domain.ModelID
	source domain.SourceID
	root   domain.RootID
}

func newDownloadFixture(t *testing.T) *downloadFixture {
	t.Helper()
	ta := newTestApp(t)
	ta.cfg.AllowPackageDownload = true
	ta.cfg.PackageTempDir = t.TempDir()

	f := &downloadFixture{
		ta:     ta,
		dir:    t.TempDir(),
		model:  "mdl-pkg",
		source: "src-pkg",
		root:   "root-pkg",
	}
	ta.models.add(&fakeModel{
		id: "mdl-pkg", sourceID: "src-pkg", displayName: "Pkg",
		state: domain.ModelPublished, versionLabel: "1.0", updatedAt: fixedNow, rowVersion: 1,
	})
	ta.sources.add(domain.Source{
		ID: "src-pkg", RootID: "root-pkg", RelPath: "pkg",
		FileKind: domain.FileDir, Status: domain.SourceActive,
	})
	ta.roots.add(domain.Root{
		ID: "root-pkg", Path: f.dir, Enabled: true, DownloadEnabled: true,
	})
	return f
}

// open 以普通读者身份调用 OpenPackage，并断言失败时没有审计。
func (f *downloadFixture) open(t *testing.T) (*domain.PackageStream, error) {
	t.Helper()
	stream, err := f.ta.OpenPackage(t.Context(), userRegular, f.model)
	if err != nil && len(f.ta.audit.actions()) != 0 {
		t.Fatalf("失败的下载不应写审计，实际写了 %v", f.ta.audit.actions())
	}
	if stream != nil {
		t.Cleanup(func() { _ = stream.Reader.Close() })
	}
	return stream, err
}

// writePackage 在包目录（或作为单文件）写入内容。
func (f *downloadFixture) writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for name, content := range files {
		abs := filepath.Join(f.dir, "pkg", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// TestOpenPackageGuardMatrix 逐条覆盖守卫顺序与错误码。
func TestOpenPackageGuardMatrix(t *testing.T) {

	cases := []struct {
		name string
		// break_ 破坏一个前提；want 是期望的哨兵错误。
		breakIt func(t *testing.T, f *downloadFixture)
		want    error
	}{
		{
			name:    "invisible model is not found",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.models.byID[f.model].restricted = true },
			want:    domain.ErrNotFound,
		},
		{
			name:    "unknown model is not found",
			breakIt: func(t *testing.T, f *downloadFixture) { f.model = "mdl-missing" },
			want:    domain.ErrNotFound,
		},
		{
			name: "unpublished beats download switch",
			breakIt: func(t *testing.T, f *downloadFixture) {
				f.ta.models.byID[f.model].state = domain.ModelPendingReview
				// 全局开关同时关闭：发布状态必须先生效（否则运维一开开关先收到 403 假信号）。
				f.ta.cfg.AllowPackageDownload = false
			},
			want: domain.ErrConflict,
		},
		{
			name: "source not active",
			breakIt: func(t *testing.T, f *downloadFixture) {
				f.ta.sources.byID[f.source].Status = domain.SourceMissing
			},
			want: domain.ErrConflict,
		},
		{
			name:    "source row vanished",
			breakIt: func(t *testing.T, f *downloadFixture) { delete(f.ta.sources.byID, f.source) },
			want:    domain.ErrConflict,
		},
		{
			name:    "global switch off",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.cfg.AllowPackageDownload = false },
			want:    domain.ErrForbidden,
		},
		{
			name:    "root download switch off",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.roots.byID[f.root].DownloadEnabled = false },
			want:    domain.ErrForbidden,
		},
		{
			// 根级"不允许"与全局开关同码（DOWNLOAD_DISABLED / 403），不是 409：
			// 409 专指资源状态（未发布 / 来源非 active）。
			name:    "root disabled",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.roots.byID[f.root].Enabled = false },
			want:    domain.ErrForbidden,
		},
		{
			name:    "rel path traversal",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.sources.byID[f.source].RelPath = "../escape" },
			want:    domain.ErrNotFound,
		},
		{
			name:    "absolute rel path",
			breakIt: func(t *testing.T, f *downloadFixture) { f.ta.sources.byID[f.source].RelPath = f.dir + "/pkg" },
			want:    domain.ErrNotFound,
		},
		{
			name: "target is a symlink",
			breakIt: func(t *testing.T, f *downloadFixture) {
				outside := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(f.dir, "pkg")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			want: domain.ErrNotFound,
		},
		{
			name: "nested symlink aborts packing",
			breakIt: func(t *testing.T, f *downloadFixture) {
				f.writeFiles(t, map[string]string{"a.json": "{}"})
				outside := t.TempDir()
				if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(f.dir, "pkg", "z-link")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			want: domain.ErrNotFound,
		},
		{
			name: "single file over limit",
			breakIt: func(t *testing.T, f *downloadFixture) {
				if err := os.RemoveAll(filepath.Join(f.dir, "pkg")); err != nil {
					t.Fatalf("rm: %v", err)
				}
				if err := os.WriteFile(filepath.Join(f.dir, "pkg"), []byte(strings.Repeat("x", 1024)), 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}
				f.ta.cfg.PackageMaxBytes = 64
			},
			want: domain.ErrPayloadTooLarge,
		},
		{
			name: "directory estimate over limit",
			breakIt: func(t *testing.T, f *downloadFixture) {
				f.writeFiles(t, map[string]string{"a.json": strings.Repeat("x", 1024)})
				f.ta.cfg.PackageMaxBytes = 64
			},
			want: domain.ErrPayloadTooLarge,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDownloadFixture(t)
			c.breakIt(t, f)
			_, err := f.open(t)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			// 超限/路径守卫失败都不得留下临时 zip。
			assertEmptyDir(t, f.ta.cfg.PackageTempDir)
		})
	}
}

// TestOpenPackageDirectoryPackAndAudit 锁定成功路径的关键可观察点：
// 附件名、精确字节数、zip 内相对路径、审计 detail 格式、Close 后临时文件消失。
func TestOpenPackageDirectoryPackAndAudit(t *testing.T) {
	f := newDownloadFixture(t)
	f.writeFiles(t, map[string]string{
		"geometry.json":  `{"format_version":"1.12.0"}`,
		"textures/a.png": "PNG",
	})

	stream, err := f.open(t)
	if err != nil {
		t.Fatalf("OpenPackage: %v", err)
	}
	if stream.Name != "pkg.zip" {
		t.Fatalf("Name=%q want pkg.zip", stream.Name)
	}
	if stream.Size <= 0 {
		t.Fatalf("Size=%d want > 0", stream.Size)
	}
	// Close 前临时文件必须存在（Content-Length 依赖它已落盘）。
	entries, err := os.ReadDir(f.ta.cfg.PackageTempDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("打包后应有 1 个临时 zip，实际 %v (err=%v)", names(entries), err)
	}
	if err := stream.Reader.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)

	if got := f.ta.audit.actions(); len(got) != 1 || got[0] != auditPackageDownload {
		t.Fatalf("audit actions = %v, want [%s]", got, auditPackageDownload)
	}
	event, ok := f.ta.audit.find(auditPackageDownload)
	if !ok {
		t.Fatal("缺少 model.package_download 审计")
	}
	if want := "version=1.0 bytes=" + itoaForTest(stream.Size); event.Detail != want {
		t.Fatalf("audit detail=%q want %q", event.Detail, want)
	}
	if event.ObjectType != "model" || event.ObjectID != string(f.model) {
		t.Fatalf("audit object = %s/%s want model/%s", event.ObjectType, event.ObjectID, f.model)
	}
}

// TestOpenPackageSingleFile 锁定直传路径：不解压、不改名、字节数来自真实文件。
func TestOpenPackageSingleFile(t *testing.T) {
	f := newDownloadFixture(t)
	payload := strings.Repeat("ysm", 100)
	if err := os.RemoveAll(filepath.Join(f.dir, "pkg")); err != nil {
		t.Fatalf("rm dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "pkg"), []byte(payload), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	stream, err := f.open(t)
	if err != nil {
		t.Fatalf("OpenPackage: %v", err)
	}
	if stream.Name != "pkg" {
		t.Fatalf("Name=%q want pkg", stream.Name)
	}
	if stream.Size != int64(len(payload)) {
		t.Fatalf("Size=%d want %d", stream.Size, len(payload))
	}
	// 单文件不落临时目录。
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// TestOpenPackageMissingTarget 与"根目录被删"分开覆盖：目标消失与根不可用都要 404，
// 而不是把 OS 错误漏给客户端。
func TestOpenPackageMissingTarget(t *testing.T) {
	f := newDownloadFixture(t)
	if _, err := f.open(t); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}

	f2 := newDownloadFixture(t)
	if err := os.RemoveAll(f2.dir); err != nil {
		t.Fatalf("rm root: %v", err)
	}
	if _, err := f2.open(t); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("root gone: err = %v, want ErrNotFound", err)
	}
}

// TestOpenPackageCancelledStopsPacking 断言 ctx 取消会让打包中止且不留临时文件。
func TestOpenPackageCancelledStopsPacking(t *testing.T) {
	f := newDownloadFixture(t)
	f.writeFiles(t, map[string]string{"a.json": "{}", "b.json": "{}"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.ta.OpenPackage(ctx, userRegular, f.model); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want %v", err, context.Canceled)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// TestOpenPackageInvalidRootPathLeavesNoTemp 覆盖"根路径配置错了"的场景：
// 打包失败必须清掉已创建的临时文件（否则一次坏配置就能把磁盘写满）。
func TestOpenPackageInvalidRootPathLeavesNoTemp(t *testing.T) {
	f := newDownloadFixture(t)
	f.writeFiles(t, map[string]string{"a.json": "{}"})
	// 临时目录里放一个"不是目录"的根路径。
	notDir := filepath.Join(f.dir, "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.ta.roots.byID[f.root].Path = notDir
	if _, err := f.open(t); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// TestValidPackageName 锁定名字口径（与 internal/scanner 的 validName 一致）。
func TestValidPackageName(t *testing.T) {
	ok := []string{"pkg", "模型_1.0", "a b", "a-b_c.zip", "子目录"}
	bad := []string{"", ".", "..", "a/b", `a\b`, "../escape", "/abs", "C:evil", "a\x00b", "a\x1fb"}
	for _, name := range ok {
		if !validPackageName(name) {
			t.Fatalf("validPackageName(%q) = false, want true", name)
		}
	}
	for _, name := range bad {
		if validPackageName(name) {
			t.Fatalf("validPackageName(%q) = true, want false", name)
		}
	}
}

// TestCleanPackageRel 锁定 rel_path 口径：穿越、绝对路径、盘符、反斜杠一律拒绝。
func TestCleanPackageRel(t *testing.T) {
	good := []string{"pkg", "a/b/c.zip", "模型_1.0/textures"}
	bad := []string{"", ".", "..", "../x", "a/../b", "/abs", "a/b/", `a\b`, "C:/x", "a\x00b"}
	for _, rel := range good {
		if _, err := cleanPackageRel(rel); err != nil {
			t.Fatalf("cleanPackageRel(%q) = %v, want nil", rel, err)
		}
	}
	for _, rel := range bad {
		if _, err := cleanPackageRel(rel); !errors.Is(err, errUnsafePackagePath) {
			t.Fatalf("cleanPackageRel(%q) = %v, want errUnsafePackagePath", rel, err)
		}
	}
}

// ---- 小工具 ----

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("临时目录残留 %v", names(entries))
	}
}

func names(entries []os.DirEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func itoaForTest(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// TestPackageAuditDetail 锁定审计 detail 格式：`version=<label> bytes=<n>`，
// 没有版本号时用 "-" 占位（否则 `version= bytes=949` 会被当成少了一个字段）。
func TestPackageAuditDetail(t *testing.T) {
	cases := []struct {
		label string
		size  int64
		want  string
	}{
		{"1.0", 949, "version=1.0 bytes=949"},
		{"", 0, "version=- bytes=0"},
		{"v2", 1 << 20, "version=v2 bytes=1048576"},
	}
	for _, c := range cases {
		if got := packageAuditDetail(c.label, c.size); got != c.want {
			t.Fatalf("packageAuditDetail(%q, %d) = %q, want %q", c.label, c.size, got, c.want)
		}
	}
}
