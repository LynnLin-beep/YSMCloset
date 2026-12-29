package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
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
	hook := &recordingIngest{}
	sc := newScanner(t, store, hook)

	first, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if first.Added != 3 || !first.Complete {
		t.Fatalf("first report = %+v", first)
	}

	// 第二次：完全没变，也不得重复入队 ingest 作业。
	second, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if second.Added != 0 || second.Changed != 0 || second.Unchanged != 3 || second.Candidates != 0 {
		t.Fatalf("second report = %+v", second)
	}
	if got := len(hook.relPaths()); got != 3 {
		t.Fatalf("enqueued %d times after unchanged rescan, want 3 (no duplicate enqueue)", got)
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

	// 文件重新出现 -> 不再 missing（内容/时间戳已变，因此按变化处理，回到待审）。
	mustWrite(t, filepath.Join(root, "plain", "model.ysm"), "YSMONE")
	fifth, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("fifth reconcile: %v", err)
	}
	if fifth.Missing != 0 {
		t.Fatalf("fifth Missing = %d, want 0", fifth.Missing)
	}
	back, _ := store.source(testRootID, "plain/model.ysm")
	if back.Status == domain.SourceMissing {
		t.Fatalf("reappeared source is still missing")
	}
	if fifth.Unchanged+fifth.Changed != 3 {
		t.Fatalf("fifth report = %+v, want 3 seen candidates", fifth)
	}
}

func TestReconcileReactivatesUnchangedMissingSource(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	if _, err := sc.Reconcile(context.Background(), testRootID, ModeFull); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	// 模拟上轮被误标 missing，但文件本身一字未改：本轮必须重新置为 active。
	store.setSourceStatus(testRootID, "plain/model.ysm", domain.SourceMissing)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if rep.Unchanged != 3 || rep.Changed != 0 {
		t.Fatalf("report = %+v, want 3 unchanged", rep)
	}
	src, _ := store.source(testRootID, "plain/model.ysm")
	if src.Status != domain.SourceActive {
		t.Fatalf("status = %q, want active for a reappearing unchanged source", src.Status)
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

func TestReconcileQuickModeSkipsFileDigest(t *testing.T) {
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
		switch src.FileKind {
		case domain.FileDir:
			// 目录摘要代价低，两种模式都计算：否则深层变化会漏检。
			if src.ContentDigest == "" {
				t.Fatalf("quick mode skipped directory digest for %q", src.RelPath)
			}
		default:
			if src.ContentDigest != "" {
				t.Fatalf("quick mode computed a file digest for %q: %q", src.RelPath, src.ContentDigest)
			}
		}
	}

	// 包目录深层改动在快速模式下仍必须被检出（目录摘要比对）。
	mustWrite(t, filepath.Join(root, "model-a", "textures", "skin.png"), "PNGDATA-V3")
	second, err := sc.Reconcile(context.Background(), testRootID, ModeQuick)
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if second.Changed != 1 {
		t.Fatalf("Changed = %d, want 1 (目录深层变化漏检)", second.Changed)
	}

	// 随后的全量对账把文件摘要补齐。
	third, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("third reconcile: %v", err)
	}
	if third.Changed != 1 {
		t.Fatalf("Changed = %d, want 1 when backfilling digests", third.Changed)
	}
	for _, src := range store.sourcesOf(testRootID) {
		if src.ContentDigest == "" {
			t.Fatalf("source %q still has no digest after a full scan", src.RelPath)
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

func TestReconcileCancelledContext(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sc.Reconcile(ctx, testRootID, ModeFull); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := store.relPaths(testRootID); len(got) != 0 {
		t.Fatalf("sources = %v, want none", got)
	}
}

func TestReconcileUnknownMode(t *testing.T) {
	store := newStubStore()
	store.addRoot(testRootID, t.TempDir(), true)
	sc := newScanner(t, store, nil)
	if _, err := sc.Reconcile(context.Background(), testRootID, Mode("incremental")); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
}

// TestReconcileSameRootSerialized 验证同一个根上的两路并发对账不会拿到同一代次、
// 不会重复登记来源，且都完整成功。
func TestReconcileSameRootSerialized(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	const n = 4
	reports := make([]domain.ScanReport, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			reports[i], errs[i] = sc.Reconcile(context.Background(), testRootID, ModeFull)
		}(i)
	}
	wg.Wait()

	gens := map[int64]bool{}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("reconcile %d: %v", i, errs[i])
		}
		if !reports[i].Complete {
			t.Fatalf("reconcile %d incomplete: %+v", i, reports[i].Diagnostics)
		}
		if gens[reports[i].ScanGeneration] {
			t.Fatalf("duplicate scan generation %d across concurrent reconciles", reports[i].ScanGeneration)
		}
		gens[reports[i].ScanGeneration] = true
	}
	if got := store.relPaths(testRootID); !equalStrings(got, []string{"model-a", "outer", "plain/model.ysm"}) {
		t.Fatalf("sources = %v", got)
	}
}

// errInjectedRetry 是"让外层 WithTx 重跑整段回调"的注入信号。
//
// 措辞刻意不长得像真死锁（不含 "Error 1213"/"Deadlock found"）：真实的 MariaDB 适配器
// 会按错误串识别死锁；用例假件只负责模拟"回调被重跑一次"这个结果。
var errInjectedRetry = errors.New("injected: simulate whole-transaction rerun")

// retryOnceOnDeadlockStore 模拟 MariaDB 版 WithTx 的事务级重试（42d3e12）：
// 首次**写入型**事务在回调成功后返回注入错误，stubStore 据此回滚（与 InnoDB 的 1213
// 回滚同形），然后整段重跑回调一次。只读事务不重试——真实死锁只发生在写路径上。
type retryOnceOnDeadlockStore struct {
	*stubStore
	writeCalls int // 写入型回调被调用的次数（含重跑）
}

func (s *retryOnceOnDeadlockStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	for attempt := 1; ; attempt++ {
		wrote := false
		err := s.stubStore.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			if fnErr := fn(ctx, writeFlagTx{Tx: tx, wrote: &wrote}); fnErr != nil {
				return fnErr
			}
			if attempt == 1 && wrote {
				return errInjectedRetry // 死锁：本次事务整体回滚
			}
			return nil
		})
		if wrote {
			s.writeCalls++
		}
		if errors.Is(err, errInjectedRetry) {
			continue // 重试只发生在最外层：整段重跑回调
		}
		return err
	}
}

// writeFlagTx 记录"本次事务执行过写入"，供 retryOnceOnDeadlockStore 决定是否注入重跑。
type writeFlagTx struct {
	app.Tx
	wrote *bool
}

func (t writeFlagTx) Sources() app.SourceRepo {
	return writeFlagSources{SourceRepo: t.Tx.Sources(), wrote: t.wrote}
}

type writeFlagSources struct {
	app.SourceRepo
	wrote *bool
}

func (s writeFlagSources) Upsert(ctx context.Context, src domain.Source) (*domain.Source, error) {
	*s.wrote = true
	return s.SourceRepo.Upsert(ctx, src)
}

func (s writeFlagSources) MarkMissingNotSeen(ctx context.Context, rootID domain.RootID, scanGeneration int64, now time.Time) (int64, error) {
	*s.wrote = true
	return s.SourceRepo.MarkMissingNotSeen(ctx, rootID, scanGeneration, now)
}

// TestReconcileReportNotDoubledByTransactionRetry 钉住"重跑不翻倍"。
//
// 首次写事务在 3 个候选都登记完成后被注入失败并整体回滚，WithTx 重跑整段回调；
// 计数若直接累加 rep（或跨尝试累积），同一轮对账就会报成 added=6——运维会以为
// 目录里多出 3 个来源，之后的核对全部对不上。
func TestReconcileReportNotDoubledByTransactionRetry(t *testing.T) {
	root := buildTree(t)
	store := newStubStore()
	store.addRoot(testRootID, root, true)
	retry := &retryOnceOnDeadlockStore{stubStore: store}
	sc := New(Deps{Store: retry, IDs: &seqIDs{}})

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if retry.writeCalls != 2 {
		t.Fatalf("写入型回调被调用 %d 次，want 2（用例没触发重跑，下面的断言就没有意义）", retry.writeCalls)
	}
	if rep.Added != 3 || rep.Candidates != 3 || rep.Changed != 0 || rep.Unchanged != 0 || rep.Missing != 0 {
		t.Fatalf("report = %+v want added=3 candidates=3 changed=0 unchanged=0 missing=0（重跑不得翻倍）", rep)
	}
	if rep.ScanGeneration != 1 {
		t.Fatalf("ScanGeneration = %d, want 1（被回滚的那次尝试不该推进代次）", rep.ScanGeneration)
	}
	if got := store.relPaths(testRootID); !equalStrings(got, []string{"model-a", "outer", "plain/model.ysm"}) {
		t.Fatalf("sources = %v, want 3 个（重跑只留一份）", got)
	}
}
