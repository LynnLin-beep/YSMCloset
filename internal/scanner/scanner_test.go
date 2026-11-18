package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

const testRootID = domain.RootID("root-1")

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// buildTree 构造合成目录：
//
//	model-a/            包目录（manifest.json + geometry.json + textures/）
//	plain/              普通目录：model.ysm 是候选，notes.txt 被忽略
//	outer/              包目录，内含嵌套包目录 inner（inner 不得重复登记）
//	outer/inner/        manifest.json
func buildTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "model-a", "manifest.json"), `{"format_version":"1.0"}`)
	mustWrite(t, filepath.Join(root, "model-a", "geometry.json"), `{"bones":[]}`)
	mustWrite(t, filepath.Join(root, "model-a", "textures", "skin.png"), "PNGDATA")
	mustWrite(t, filepath.Join(root, "plain", "model.ysm"), "YSMONE")
	mustWrite(t, filepath.Join(root, "plain", "notes.txt"), "irrelevant")
	mustWrite(t, filepath.Join(root, "outer", "manifest.json"), `{"nested":true}`)
	mustWrite(t, filepath.Join(root, "outer", "inner", "manifest.json"), `{"inner":true}`)
	return root
}

func newScanner(t *testing.T, store *stubStore, hook IngestEnqueuer) *Scanner {
	t.Helper()
	return New(Deps{Store: store, IDs: &seqIDs{}, Ingest: hook})
}

func TestReconcileSyntheticTree(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	hook := &recordingIngest{}

	sc := newScanner(t, store, hook)
	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !rep.Complete {
		t.Fatalf("Complete = false, diagnostics = %+v", rep.Diagnostics)
	}
	if rep.Errors != 0 {
		t.Fatalf("Errors = %d, want 0 (%+v)", rep.Errors, rep.Diagnostics)
	}
	if rep.Candidates != 3 || rep.Added != 3 || rep.Changed != 0 || rep.Unchanged != 0 || rep.Missing != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.ScanGeneration != 1 {
		t.Fatalf("ScanGeneration = %d, want 1", rep.ScanGeneration)
	}
	if got := store.relPaths(testRootID); !equalStrings(got, []string{"model-a", "outer", "plain/model.ysm"}) {
		t.Fatalf("sources = %v", got)
	}
	if got := hook.relPaths(); !equalStrings(got, []string{"model-a", "outer", "plain/model.ysm"}) {
		t.Fatalf("enqueued = %v", got)
	}
	for _, src := range store.sourcesOf(testRootID) {
		if src.ContentDigest == "" {
			t.Fatalf("source %q has empty digest", src.RelPath)
		}
		if src.Status != domain.SourcePending {
			t.Fatalf("source %q status = %q, want pending", src.RelPath, src.Status)
		}
		if src.Generation != 1 {
			t.Fatalf("source %q generation = %d, want 1", src.RelPath, src.Generation)
		}
	}
}

func TestReconcileChangeDetectionAndMissing(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	first, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if first.Added != 3 || !first.Complete {
		t.Fatalf("first report = %+v", first)
	}

	// 第二次：完全没变。
	second, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if second.Added != 0 || second.Changed != 0 || second.Unchanged != 3 || second.Candidates != 0 {
		t.Fatalf("second report = %+v", second)
	}
	if second.ScanGeneration != 2 {
		t.Fatalf("ScanGeneration = %d, want 2", second.ScanGeneration)
	}

	// 修改包目录内的文件 -> 目录摘要变化 -> 该包目录变成 changed。
	mustWrite(t, filepath.Join(root, "model-a", "textures", "skin.png"), "PNGDATA-V2")
	third, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("third reconcile: %v", err)
	}
	if third.Changed != 1 || third.Unchanged != 2 {
		t.Fatalf("third report = %+v", third)
	}
	src, ok := store.source(testRootID, "model-a")
	if !ok {
		t.Fatal("model-a source missing")
	}
	if src.Generation != 2 {
		t.Fatalf("model-a generation = %d, want 2 after change", src.Generation)
	}
	if src.Status != domain.SourcePending {
		t.Fatalf("changed source status = %q, want pending", src.Status)
	}

	// 删除文件候选 -> 完整对账 -> 标记 missing。
	if err := os.Remove(filepath.Join(root, "plain", "model.ysm")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	fourth, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("fourth reconcile: %v", err)
	}
	if !fourth.Complete {
		t.Fatalf("fourth Complete = false (%+v)", fourth.Diagnostics)
	}
	if fourth.Missing != 1 {
		t.Fatalf("fourth Missing = %d, want 1", fourth.Missing)
	}
	gone, ok := store.source(testRootID, "plain/model.ysm")
	if !ok {
		t.Fatal("missing source row should be kept")
	}
	if gone.Status != domain.SourceMissing {
		t.Fatalf("status = %q, want missing", gone.Status)
	}
	if store.markMissingCalls() == 0 {
		t.Fatal("MarkMissingNotSeen was never called")
	}

	// 文件重新出现 -> 不再 missing，状态回到 active。
	mustWrite(t, filepath.Join(root, "plain", "model.ysm"), "YSMONE")
	fifth, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("fifth reconcile: %v", err)
	}
	if fifth.Missing != 0 {
		t.Fatalf("fifth Missing = %d, want 0", fifth.Missing)
	}
	back, _ := store.source(testRootID, "plain/model.ysm")
	if back.Status != domain.SourceActive {
		t.Fatalf("reappeared status = %q, want active", back.Status)
	}
}

func TestReconcileIncompleteDoesNotMarkMissing(t *testing.T) {
	root := buildTree(t)
	// 符号链接被拒绝 -> 遍历不完整。
	if err := os.Symlink(filepath.Join(root, "plain", "model.ysm"), filepath.Join(root, "plain", "link.ysm")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	first, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if first.Complete {
		t.Fatal("Complete = true despite rejected symlink")
	}
	if first.Errors == 0 {
		t.Fatal("Errors = 0, want at least 1 for rejected symlink")
	}
	if !hasDiag(first.Diagnostics, DiagSymlinkRejected) {
		t.Fatalf("diagnostics = %+v, want %s", first.Diagnostics, DiagSymlinkRejected)
	}
	if got := store.relPaths(testRootID); !equalStrings(got, []string{"model-a", "outer", "plain/model.ysm"}) {
		t.Fatalf("sources = %v", got)
	}

	// 删掉一个候选并重扫：不完整 -> 不得标记 missing。
	if err := os.Remove(filepath.Join(root, "outer", "manifest.json")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	second, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if second.Complete {
		t.Fatal("Complete = true, want false")
	}
	if second.Missing != 0 {
		t.Fatalf("Missing = %d, want 0 when incomplete", second.Missing)
	}
	if store.markMissingCalls() != 0 {
		t.Fatal("MarkMissingNotSeen must not run when the scan is incomplete")
	}
	src, ok := store.source(testRootID, "outer")
	if !ok {
		t.Fatal("outer source should still exist")
	}
	if src.Status == domain.SourceMissing {
		t.Fatal("incomplete scan must not mark sources missing")
	}
}

func TestReconcileCaseConflict(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "Model.ysm"), "AAA")
	mustWrite(t, filepath.Join(root, "model.ysm"), "BBB")
	store := newStubStore()
	store.addRoot(testRootID, root, true)

	sc := newScanner(t, store, nil)
	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rep.Complete {
		t.Fatal("Complete = true, want false for case conflict")
	}
	if !hasDiag(rep.Diagnostics, DiagPathCaseConflict) {
		t.Fatalf("diagnostics = %+v, want %s", rep.Diagnostics, DiagPathCaseConflict)
	}
	if rep.Candidates != 0 {
		t.Fatalf("Candidates = %d, want 0 (both conflicting names rejected)", rep.Candidates)
	}
	if got := store.relPaths(testRootID); len(got) != 0 {
		t.Fatalf("sources = %v, want none", got)
	}
}

func TestReconcileDepthLimit(t *testing.T) {
	root := t.TempDir()
	// 浅层候选：仍然必须被登记。
	mustWrite(t, filepath.Join(root, "shallow.ysm"), "YSM")
	// 深层候选：深度 18，超过 16 上限。
	deep := root
	for i := 0; i < 18; i++ {
		deep = filepath.Join(deep, "d")
	}
	mustWrite(t, filepath.Join(deep, "deep.ysm"), "YSM")

	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rep.Complete {
		t.Fatal("Complete = true, want false when depth limit hit")
	}
	if !hasDiag(rep.Diagnostics, DiagDepthExceeded) {
		t.Fatalf("diagnostics = %+v, want %s", rep.Diagnostics, DiagDepthExceeded)
	}
	if got := store.relPaths(testRootID); !equalStrings(got, []string{"shallow.ysm"}) {
		t.Fatalf("sources = %v, want [shallow.ysm]", got)
	}
}

func TestReconcileQuickModeSkipsDigest(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeQuick)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if rep.Added != 3 {
		t.Fatalf("Added = %d, want 3", rep.Added)
	}
	for _, src := range store.sourcesOf(testRootID) {
		if src.ContentDigest != "" {
			t.Fatalf("quick mode computed digest for %q: %q", src.RelPath, src.ContentDigest)
		}
	}
}

func TestReconcileRootErrors(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	if _, err := sc.Reconcile(context.Background(), domain.RootID("nope"), ModeFull); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown root err = %v, want ErrNotFound", err)
	}

	disabled := domain.RootID("root-disabled")
	store.addRoot(disabled, root, false)
	if _, err := sc.Reconcile(context.Background(), disabled, ModeFull); !errors.Is(err, ErrRootDisabled) {
		t.Fatalf("disabled root err = %v, want ErrRootDisabled", err)
	}
}

func TestReconcileIngestErrorRollsBack(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	hook := &recordingIngest{err: errors.New("queue down")}
	sc := newScanner(t, store, hook)

	if _, err := sc.Reconcile(context.Background(), testRootID, ModeFull); err == nil {
		t.Fatal("Reconcile succeeded despite ingest failure")
	}
	if got := store.relPaths(testRootID); len(got) != 0 {
		t.Fatalf("sources = %v, want rollback to empty", got)
	}
}

func TestReconcileUnknownRootPath(t *testing.T) {
	store := newStubStore()
	store.addRoot(testRootID, filepath.Join(t.TempDir(), "does-not-exist"), true)
	sc := newScanner(t, store, nil)
	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err == nil {
		t.Fatalf("Reconcile err = nil, want failure for unreadable root (%+v)", rep)
	}
	if strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("error leaks the physical path: %v", err)
	}
}

func TestValidateRelPath(t *testing.T) {
	bad := []string{
		"", ".", "..", "../evil", "a/../b", "a/../../b", "/etc/passwd",
		`C:\Windows`, "C:/Windows", `\\server\share`, "//server/share",
		"a\\b", "a\x00b", "a//b", "a/./b", "a/b/",
	}
	for _, rel := range bad {
		if validRelPath(rel) {
			t.Errorf("validRelPath(%q) = true, want false", rel)
		}
	}
	good := []string{"model.ysm", "a/b.ysm", "包/模型.zip", "a/b/c"}
	for _, rel := range good {
		if !validRelPath(rel) {
			t.Errorf("validRelPath(%q) = false, want true", rel)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasDiag(diags []domain.Diagnostic, code string) bool {
	for _, d := range diags {
		if d.Code == code {
			return true
		}
	}
	return false
}
