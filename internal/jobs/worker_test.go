package jobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// recorder 记录执行顺序与 owner 归属，用于断言「同一作业不会被两个 owner 同时完成」。
type recorder struct {
	mu       sync.Mutex
	owners   []string
	attempts []int
	ids      []domain.JobID
}

func (r *recorder) add(j *domain.Job) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owners = append(r.owners, j.LeaseOwner)
	r.attempts = append(r.attempts, j.Attempts)
	r.ids = append(r.ids, j.ID)
	return len(r.owners)
}

func (r *recorder) snapshot() (owners []string, attempts []int, ids []domain.JobID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.owners...), append([]int(nil), r.attempts...), append([]domain.JobID(nil), r.ids...)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.owners)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// startRun 在后台运行队列，返回 cancel 与结束信号。
func startRun(t *testing.T, q *Queue, owner string, fn func(context.Context, *domain.Job) error) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx, owner, fn) }()
	return cancel, done
}

func stopRun(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil on cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestRunExecutesJobAndStops(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond)

	id, created, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, Payload: `{"rootId":"r1"}`})
	if err != nil || !created {
		t.Fatalf("enqueue: %q %v %v", id, created, err)
	}

	rec := &recorder{}
	ran := make(chan struct{})
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		close(ran)
		return nil
	})
	<-ran
	waitFor(t, 2*time.Second, "job succeeded", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job(id)
	if job.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", job.Attempts)
	}
	if job.FinishedAt == nil {
		t.Fatal("FinishedAt is nil for a succeeded job")
	}
	if job.LeaseOwner != "" || job.LeaseExpiresAt != nil {
		t.Fatalf("lease not cleared: owner=%q expires=%v", job.LeaseOwner, job.LeaseExpiresAt)
	}
	if owners, _, ids := rec.snapshot(); len(owners) != 1 || owners[0] != "owner-a" || ids[0] != id {
		t.Fatalf("executions = %v %v", owners, ids)
	}
}

func TestRunRetriesTransientUpToThree(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "k1"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	rec := &recorder{}
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		return WithClass(errors.New("network glitch"), domain.ErrorTransient)
	})
	waitFor(t, 3*time.Second, "job failed after retries", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobFailed
	})
	stopRun(t, cancel, done)

	job, _ := store.job(id)
	if job.Attempts != domain.DefaultRetryPolicy.MaxAttempts {
		t.Fatalf("attempts = %d, want %d", job.Attempts, domain.DefaultRetryPolicy.MaxAttempts)
	}
	if got := rec.count(); got != domain.DefaultRetryPolicy.MaxAttempts {
		t.Fatalf("executions = %d, want %d", got, domain.DefaultRetryPolicy.MaxAttempts)
	}
	if !strings.Contains(job.LastError, "network glitch") {
		t.Fatalf("LastError = %q", job.LastError)
	}
	if _, attempts, _ := rec.snapshot(); attempts[0] != 1 || attempts[2] != 3 {
		t.Fatalf("attempts seen by handler = %v, want 1..3", attempts)
	}
}

func TestRunTransientThenSuccess(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "k2"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	rec := &recorder{}
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		if rec.add(j) == 1 {
			return WithClass(errors.New("retry me"), domain.ErrorTransient)
		}
		return nil
	})
	waitFor(t, 3*time.Second, "job succeeded", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job(id)
	if job.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", job.Attempts)
	}
	if job.LastError != "" {
		t.Fatalf("LastError = %q, want empty after success", job.LastError)
	}
}

func TestRunNonTransientFailsImmediately(t *testing.T) {
	for _, class := range []domain.ErrorClass{domain.ErrorCorrupt, domain.ErrorUnsupported, domain.ErrorQuota, domain.ErrorDenied} {
		t.Run(string(class), func(t *testing.T) {
			store := newMemStore()
			q := newTestQueue(store, newFakeClock(), &seqIDs{}).
				WithLease(2 * time.Second).
				WithIdleInterval(time.Millisecond)

			id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "k-" + string(class)})
			if err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			rec := &recorder{}
			cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
				rec.add(j)
				return WithClass(errors.New("bad package"), class)
			})
			waitFor(t, 3*time.Second, "job failed", func() bool {
				j, ok := store.job(id)
				return ok && j.State == domain.JobFailed
			})
			stopRun(t, cancel, done)

			job, _ := store.job(id)
			if job.Attempts != 1 || rec.count() != 1 {
				t.Fatalf("attempts = %d, executions = %d; want 1", job.Attempts, rec.count())
			}
		})
	}
}

func TestRunUnclassifiedErrorFails(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "k3"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	rec := &recorder{}
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		return errors.New("plain failure")
	})
	waitFor(t, 3*time.Second, "job failed", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobFailed
	})
	stopRun(t, cancel, done)

	job, _ := store.job(id)
	if job.Attempts != 1 || rec.count() != 1 {
		t.Fatalf("attempts = %d, executions = %d; want 1 (未分类错误不自动重排)", job.Attempts, rec.count())
	}
}

func TestRunRecoversPanicAndKeepsWorking(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond)

	first, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "panic"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	second, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "ok"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		if j.DedupeKey == "panic" {
			panic("handler exploded")
		}
		return nil
	})
	waitFor(t, 3*time.Second, "both jobs terminal", func() bool {
		a, okA := store.job(first)
		b, okB := store.job(second)
		return okA && okB && a.State == domain.JobFailed && b.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job(first)
	if !strings.Contains(job.LastError, "panic") {
		t.Fatalf("LastError = %q, want panic marker", job.LastError)
	}
	if job.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (panic 不自动重排)", job.Attempts)
	}
}

func TestRunRequeuesExpiredOnIdle(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{}).
		WithLease(30 * time.Second).
		WithIdleInterval(time.Millisecond)

	// 进程崩死留下的 running 作业：租约已过期。
	store.seedRunning(domain.Job{
		ID:        "job-dead",
		Kind:      domain.JobIngestSource,
		DedupeKey: "dead",
		Attempts:  1,
		CreatedAt: clock.Now(),
	}, "dead-owner", clock.Now().Add(-time.Hour))

	rec := &recorder{}
	cancel, done := startRun(t, q, "owner-b", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		return nil
	})
	waitFor(t, 3*time.Second, "job reclaimed and finished", func() bool {
		j, ok := store.job("job-dead")
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job("job-dead")
	if job.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", job.Attempts)
	}
	if owners, _, _ := rec.snapshot(); len(owners) != 1 || owners[0] != "owner-b" {
		t.Fatalf("owners = %v, want [owner-b]", owners)
	}
	if _, requeues := store.stats(); requeues == 0 {
		t.Fatal("RequeueExpired was never called while idle")
	}
}

func TestRunLeaseLostIsReclaimedWithoutDuplicateJob(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	lease := 30 * time.Millisecond

	qA := newTestQueue(store, clock, &seqIDs{}).WithLease(lease).WithIdleInterval(time.Millisecond)
	qB := newTestQueue(store, clock, &seqIDs{}).WithLease(lease).WithIdleInterval(time.Millisecond)

	id, _, err := qA.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "crash"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	rec := &recorder{}
	startedA := make(chan struct{})
	aReturned := make(chan struct{})
	var once sync.Once
	cancelA, doneA := startRun(t, qA, "owner-a", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		once.Do(func() { close(startedA) })
		<-ctx.Done() // 模拟挂起/被杀：只在租约丢失被取消时返回
		close(aReturned)
		return ctx.Err()
	})
	<-startedA
	// 先确认心跳确实跑起来（否则下一步的过期判定会退化成「从未续租」）。
	waitFor(t, 2*time.Second, "first heartbeat", func() bool { return store.renewTries() > 0 })

	// 租约过期：A 的下一次心跳续租失败，A 的执行被取消且不能 Finish。
	clock.Advance(2 * lease)
	<-aReturned
	stopRun(t, cancelA, doneA)

	ranB := make(chan struct{})
	var onceB sync.Once
	cancelB, doneB := startRun(t, qB, "owner-b", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		onceB.Do(func() { close(ranB) })
		return nil
	})
	<-ranB
	waitFor(t, 3*time.Second, "job succeeded by owner-b", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancelB, doneB)

	if store.count() != 1 {
		t.Fatalf("job count = %d, want 1（重领不得重复入队）", store.count())
	}
	owners, _, ids := rec.snapshot()
	if len(owners) != 2 || owners[0] != "owner-a" || owners[1] != "owner-b" {
		t.Fatalf("owners = %v, want [owner-a owner-b]", owners)
	}
	if ids[0] != id || ids[1] != id {
		t.Fatalf("ids = %v, want both %q", ids, id)
	}
	job, _ := store.job(id)
	if job.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", job.Attempts)
	}
	if store.renewTries() == 0 {
		t.Fatal("heartbeat never attempted to renew the lease")
	}
}

func TestHeartbeatRenewsWhileRunning(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	lease := 30 * time.Millisecond
	q := newTestQueue(store, clock, &seqIDs{}).WithLease(lease).WithIdleInterval(time.Millisecond)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "hb"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	release := make(chan struct{})
	entered := make(chan struct{})
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		close(entered)
		<-release
		return nil
	})
	<-entered
	// 心跳间隔应为租期的 1/3：等待约 2 个租期，至少发生一次续租。
	waitFor(t, 3*time.Second, "heartbeat renew", func() bool {
		renew, _ := store.stats()
		return renew > 0
	})
	close(release)
	waitFor(t, 2*time.Second, "job succeeded", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)
}

func TestRunSurfacesStoreErrors(t *testing.T) {
	store := newMemStore()
	boom := errors.New("store unavailable")
	store.claimErr = boom
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).WithIdleInterval(time.Millisecond)

	err := q.Run(context.Background(), "owner-a", func(context.Context, *domain.Job) error { return nil })
	if !errors.Is(err, boom) {
		t.Fatalf("Run err = %v, want %v", err, boom)
	}
}

func TestRunArgsValidation(t *testing.T) {
	q := newTestQueue(newMemStore(), newFakeClock(), &seqIDs{})
	if err := q.Run(context.Background(), "", func(context.Context, *domain.Job) error { return nil }); err == nil {
		t.Fatal("Run with empty owner succeeded")
	}
	if err := q.Run(context.Background(), "owner", nil); err == nil {
		t.Fatal("Run with nil handler succeeded")
	}
}

func TestRunReturnsImmediatelyOnCanceledContext(t *testing.T) {
	q := newTestQueue(newMemStore(), newFakeClock(), &seqIDs{}).WithIdleInterval(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx, "owner", func(context.Context, *domain.Job) error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return on canceled context")
	}
}

func TestLastErrorTruncated(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).WithLease(2 * time.Second).WithIdleInterval(time.Millisecond)
	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "long"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	huge := strings.Repeat("x", 4096)
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		return errors.New(huge)
	})
	waitFor(t, 3*time.Second, "job failed", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobFailed
	})
	stopRun(t, cancel, done)
	job, _ := store.job(id)
	if len(job.LastError) > maxLastError {
		t.Fatalf("LastError length = %d, want <= %d", len(job.LastError), maxLastError)
	}
}
