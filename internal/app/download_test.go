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
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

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

// ---------------------------------------------------------------------------
// fix round 2 / I1：大小上限必须按"交付物字节"判定，而不是只数净内容
// ---------------------------------------------------------------------------

// TestOpenPackageEmptyFilesRespectLimit 是 I1 的回归用例（评审实测的同一条形状）：
// 400 个 0 字节文件 + 1 KiB 上限，修复前交付 49,222 B（净内容估算 0 B，48× 上限），
// 修复后必须在创建临时文件之前就 413。
func TestOpenPackageEmptyFilesRespectLimit(t *testing.T) {
	f := newDownloadFixture(t)
	if err := os.MkdirAll(filepath.Join(f.dir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 400; i++ {
		name := fmt.Sprintf("e%03d", i)
		if err := os.WriteFile(filepath.Join(f.dir, "pkg", name), nil, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	f.ta.cfg.PackageMaxBytes = 1024

	if _, err := f.open(t); !errors.Is(err, domain.ErrPayloadTooLarge) {
		t.Fatalf("err = %v, want ErrPayloadTooLarge（净内容为 0 也不能放行）", err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// TestOpenPackageEntryCountCap 断言条目数上限：病态目录（上万个空文件）
// 不能靠"净内容为 0"绕过，也不能让 entries 切片先吃掉同量级堆内存。
func TestOpenPackageEntryCountCap(t *testing.T) {
	f := newDownloadFixture(t)
	pkg := filepath.Join(f.dir, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < maxPackageEntries+1; i++ {
		if err := os.WriteFile(filepath.Join(pkg, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if _, err := f.open(t); !errors.Is(err, ErrPackageTooManyEntries) {
		t.Fatalf("err = %v, want ErrPackageTooManyEntries（条目数超过 %d；不是 size limit）", err, maxPackageEntries)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// zipSizeOf 用与生产相同的 archive/zip 默认设置复算"交付物字节数"，
// 供写入期复查的用例精确设定上限。
func zipSizeOf(t *testing.T, entries map[string][]byte) int64 {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(entries[name]); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return int64(buf.Len())
}

// TestOpenPackageOverLimitDuringWrite 钉住"交付前的大小真值"：
// 用一个 1 MiB 文件，使**估算**恰好放行而**实际交付**超过上限（deflate 的输出尾部、
// 数据描述符与中央目录都在 zw.Close() 时才落盘，写入期 fstat 只能给下界）。
// 删掉 zw.Close() 之后那次收尾复查，这个用例会变成 200 + 超限交付，从而变红；
// 写入期每 64 条的 fstat 是资源保护（防写满磁盘），不是这条契约的判据。
func TestOpenPackageOverLimitDuringWrite(t *testing.T) {
	f := newDownloadFixture(t)
	payload := make([]byte, 1<<20)
	rnd := rand.New(rand.NewSource(8)) //nolint:gosec // 只为可复现的不可压缩载荷
	if _, err := rnd.Read(payload); err != nil {
		t.Fatalf("rand: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(f.dir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "pkg", "big.bin"), payload, 0o644); err != nil {
		t.Fatalf("write big: %v", err)
	}

	// 生产口径：zip 条目名 = 包目录名/文件名。
	actual := zipSizeOf(t, map[string][]byte{"pkg/big.bin": payload})
	estimated := int64(packageEntryOverhead) + int64(2*len("pkg/big.bin")) + int64(len(payload))
	if estimated > actual-1 {
		t.Fatalf("构造失效：估算 %d 已不小于实际 %d，无法单独验证写入期复查", estimated, actual)
	}

	// 上限卡在"估算放行、实际超限"之间：只能由写入期 fstat 复查命中。
	f.ta.cfg.PackageMaxBytes = actual - 1
	if _, err := f.open(t); !errors.Is(err, domain.ErrPayloadTooLarge) {
		t.Fatalf("err = %v, want ErrPayloadTooLarge（写入期复查）", err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)

	// 上限恰好等于实际大小时必须放行，且 Content-Length 与交付字节一致。
	f2 := newDownloadFixture(t)
	if err := os.MkdirAll(filepath.Join(f2.dir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f2.dir, "pkg", "big.bin"), payload, 0o644); err != nil {
		t.Fatalf("write big: %v", err)
	}
	f2.ta.cfg.PackageMaxBytes = actual
	stream, err := f2.open(t)
	if err != nil {
		t.Fatalf("上限恰好等于实际大小时应放行：%v", err)
	}
	if stream.Size != actual {
		t.Fatalf("Size = %d, want %d（Content-Length 以落盘大小为准）", stream.Size, actual)
	}
}

// TestOpenPackageCancelDuringPacking 断言"打包进行中"取消也能停下并清理：
// 先等临时 zip 出现在 tmp 目录（说明打包已经开始），再取消。
//
// 与"进入前就取消"的用例不同，这条走的是写入循环里的 ctx 检查与失败清理路径。
func TestOpenPackageCancelDuringPacking(t *testing.T) {
	f := newDownloadFixture(t)
	pkg := filepath.Join(f.dir, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 2000 个小文件：打包耗时足够长，来得及在"临时文件已出现"之后取消。
	for i := 0; i < 2000; i++ {
		if err := os.WriteFile(filepath.Join(pkg, fmt.Sprintf("f%04d", i)), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		stream *domain.PackageStream
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stream, err := f.ta.OpenPackage(ctx, userRegular, f.model)
		done <- result{stream: stream, err: err}
	}()

	// 等临时 zip 出现（每 200µs 检查一次，最多 5s）。
	deadline := time.Now().Add(5 * time.Second)
	seen := false
	for time.Now().Before(deadline) {
		if entries, err := os.ReadDir(f.ta.cfg.PackageTempDir); err == nil && len(entries) > 0 {
			seen = true
			break
		}
		select {
		case res := <-done:
			// 还没看到临时文件就结束了：说明打包快到无法在"进行中"取消。
			if res.stream != nil {
				_ = res.stream.Reader.Close()
			}
			t.Skipf("打包在观察到临时文件前就结束（err=%v），本环境无法覆盖进行中取消", res.err)
		default:
		}
		time.Sleep(200 * time.Microsecond)
	}
	if !seen {
		t.Fatal("5s 内没有观察到临时 zip，打包可能没有开始")
	}
	cancel()

	res := <-done
	if res.stream != nil {
		_ = res.stream.Reader.Close()
		t.Fatal("取消后不应返回可用流")
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", res.err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}

// TestWindowsIllegalPackageNames 覆盖 Windows 解压侧的非法形态（fix round 2）：
// 下载侧是产出 zip 的一方，这些名字进包就等于交付一个"在 Windows 上解不出来"的包。
func TestWindowsIllegalPackageNames(t *testing.T) {
	illegal := []string{
		"a:b", "a*b", "a?b", `a"b`, "a<b", "a>b", "a|b",
		"trailing.", "trailing ", "trailing..",
		"CON", "con", "Con.txt", "PRN", "AUX", "NUL", "nul.json",
		"COM1", "com9.txt", "LPT1", "lpt9",
	}
	for _, name := range illegal {
		if validPackageName(name) {
			t.Fatalf("validPackageName(%q) = true, want false（Windows 非法形态）", name)
		}
	}
	legal := []string{"console.txt", "com10", "lpt0", "nul_.txt", "a-b_c.d", "模型_1.0", "a b"}
	for _, name := range legal {
		if !validPackageName(name) {
			t.Fatalf("validPackageName(%q) = false, want true", name)
		}
	}
}

// TestPackageProbeSkipsAudit 断言 HEAD 探活不写下载审计（审计记的是"取走了包"）。
func TestPackageProbeSkipsAudit(t *testing.T) {
	f := newDownloadFixture(t)
	if err := os.RemoveAll(filepath.Join(f.dir, "pkg")); err != nil {
		t.Fatalf("rm dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "pkg"), []byte("payload"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	stream, err := f.ta.OpenPackage(WithPackageProbe(context.Background()), userRegular, f.model)
	if err != nil {
		t.Fatalf("OpenPackage(probe): %v", err)
	}
	_ = stream.Reader.Close()
	if got := f.ta.audit.actions(); len(got) != 0 {
		t.Fatalf("探活不应写审计，实际 %v", got)
	}

	// 同样的请求不带探活标记时必须写审计（对照组）。
	stream, err = f.ta.OpenPackage(context.Background(), userRegular, f.model)
	if err != nil {
		t.Fatalf("OpenPackage: %v", err)
	}
	_ = stream.Reader.Close()
	if got := f.ta.audit.actions(); len(got) != 1 || got[0] != auditPackageDownload {
		t.Fatalf("取件应写一条 %s 审计，实际 %v", auditPackageDownload, got)
	}
}

// ---------------------------------------------------------------------------
// fix round 3：panic 清理（m7）、名字口径 parity（m2）、条目数上限文案（m3）
// ---------------------------------------------------------------------------

// TestBuildTempPackageCleansUpOnEveryPath 覆盖临时 zip 的三条退出路径：
// panic（m7 的核心）、build 返回错误、以及正常交接后由 Close 删除。
//
// 为什么必须覆盖 panic：写入循环依赖 archive/zip 与源文件读取，任何意外 panic
// 若走不到 cleanup，就会在 <data-dir>/tmp 留下 pkg-*.zip（评审实测过）。
func TestBuildTempPackageCleansUpOnEveryPath(t *testing.T) {
	f := newDownloadFixture(t)

	t.Run("panic", func(t *testing.T) {
		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			_, _ = f.ta.buildTempPackage("x.zip", func(*os.File) (int64, error) {
				panic("boom in write loop")
			})
		}()
		if !panicked {
			t.Fatal("panic 必须继续向上传播（清理不能吞掉它）")
		}
		assertEmptyDir(t, f.ta.cfg.PackageTempDir)
	})

	t.Run("build error", func(t *testing.T) {
		wantErr := errors.New("write failed")
		if _, err := f.ta.buildTempPackage("x.zip", func(*os.File) (int64, error) {
			return 0, wantErr
		}); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		assertEmptyDir(t, f.ta.cfg.PackageTempDir)
	})

	t.Run("handed off", func(t *testing.T) {
		stream, err := f.ta.buildTempPackage("x.zip", func(tmp *os.File) (int64, error) {
			if _, err := tmp.WriteString("payload"); err != nil {
				return 0, err
			}
			st, err := tmp.Stat()
			if err != nil {
				return 0, err
			}
			return st.Size(), nil
		})
		if err != nil {
			t.Fatalf("buildTempPackage: %v", err)
		}
		// 交接之后临时文件必须存在（Content-Length 依赖它已落盘）。
		entries, err := os.ReadDir(f.ta.cfg.PackageTempDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("交接后应有 1 个临时 zip，实际 %v (err=%v)", names(entries), err)
		}
		if err := stream.Reader.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		assertEmptyDir(t, f.ta.cfg.PackageTempDir)
	})
}

// TestPackageNameParity 锁定与扫描器的**单向**口径（fix round 3 / m2）：
// 扫描器拒绝的名字，下载必须也拒绝；允许下载更严格（Windows 非法形态），
// 不允许反向。扫描器一侧的口径由 internal/scanner 的
// TestValidNameRejectsUnsafeNames / TestValidRelPathRejectsTraversal 锁定，
// 两边各锁一半——这里没有自动 parity 机制，两份实现是有意的。
func TestPackageNameParity(t *testing.T) {
	// 扫描器拒绝集（抄自 internal/scanner/walk.go 的 validName）。
	scannerRejects := []string{
		"", ".", "..", "a/b", `a\b`, "/abs", "C:evil", "//server/share",
		"a\x00b", "a\x1fb", "a\x7fb",
	}
	for _, name := range scannerRejects {
		if validPackageName(name) {
			t.Fatalf("parity 违约：扫描器拒绝 %q，下载却接受", name)
		}
	}
	// 两边都接受的名字（共同子集）。
	both := []string{"pkg", "模型_1.0", "a b", "a-b_c.d", "console.txt", "com10"}
	for _, name := range both {
		if !validPackageName(name) {
			t.Fatalf("validPackageName(%q) = false, want true（两边都该接受）", name)
		}
	}
	// 允许的差异方向：扫描器接受、下载拒绝（Windows 解压侧非法形态）。
	downloadOnly := []string{"ab:c", "a*b", "a?b", `a"b`, "a<b", "a>b", "a|b", "CON", "NUL.txt", "COM1", "LPT9", "trailing.", "trailing "}
	for _, name := range downloadOnly {
		if validPackageName(name) {
			t.Fatalf("validPackageName(%q) = true；这些是下载侧必须额外拒绝的 Windows 非法形态", name)
		}
	}
	// rel_path 层面的单向关系同样成立。
	for _, rel := range []string{"../x", "a/../b", "/abs", `a\b`, "a\x00b"} {
		if _, err := cleanPackageRel(rel); err == nil {
			t.Fatalf("cleanPackageRel(%q) = nil, want error（扫描器拒绝的 rel_path 下载也必须拒绝）", rel)
		}
	}
}

// captureHandler 是一个把日志记录留在内存里的 slog.Handler（只用于测试断言）。
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) all() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}

// TestPackageEntryRejectedLogsRelativePath 断言"整包 404"之前留下可定位的告警（m2）：
// 日志必须带 zip 相对条目名，且**不能**带根目录绝对路径。
func TestPackageEntryRejectedLogsRelativePath(t *testing.T) {
	f := newDownloadFixture(t)
	pkg := filepath.Join(f.dir, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Linux 上合法、Windows 上非法：扫描器会接受，下载必须拒绝并留下告警。
	if err := os.WriteFile(filepath.Join(pkg, "ab:c"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	cap := &captureHandler{}
	f.ta.App.log = slog.New(cap)

	if _, err := f.open(t); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound（fail-closed）", err)
	}

	records := cap.all()
	if len(records) == 0 {
		t.Fatal("条目被拒时必须留下 Warn 日志：否则「列表可见、下载永远 404」无从排查")
	}
	found := false
	for _, r := range records {
		var entry, reason string
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "entry":
				entry = a.Value.String()
			case "reason":
				reason = a.Value.String()
			}
			return true
		})
		if entry != "pkg/ab:c" {
			continue
		}
		found = true
		if reason != "unsafe name" {
			t.Fatalf("reason = %q, want unsafe name", reason)
		}
		if strings.Contains(r.Message+entry, f.dir) {
			t.Fatalf("日志泄露了根目录绝对路径 %q：msg=%q entry=%q", f.dir, r.Message, entry)
		}
	}
	if !found {
		t.Fatalf("日志里没有 entry=pkg/ab:c 的记录：%v", records)
	}
}

// TestOpenPackageEntryCountBoundary 锁定条目数上限的**边界方向**：
// 恰好 maxPackageEntries 条必须放行（上限是"至多 10000"，不是"少于 10000"），
// 多一条才拒。与 TestOpenPackageEntryCountCap 成对，避免把边界写成 off-by-one。
func TestOpenPackageEntryCountBoundary(t *testing.T) {
	f := newDownloadFixture(t)
	pkg := filepath.Join(f.dir, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < maxPackageEntries; i++ {
		if err := os.WriteFile(filepath.Join(pkg, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	stream, err := f.open(t)
	if err != nil {
		t.Fatalf("恰好 %d 条应放行：%v", maxPackageEntries, err)
	}
	if stream.Size <= 0 {
		t.Fatalf("Size = %d, want > 0", stream.Size)
	}
	if err := stream.Reader.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	assertEmptyDir(t, f.ta.cfg.PackageTempDir)
}
