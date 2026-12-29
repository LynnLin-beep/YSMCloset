package jobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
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

// TestRunLeaseLostIsReclaimedWithoutDuplicateJob 模拟「worker 被杀」后的中断恢复：
// A 的执行体不响应取消（模拟挂起/崩溃边缘），租约过期后 B 重领同一作业并完成；
// A 迟到的完成不得覆盖 B 的结果，也不得产生第二条作业。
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
	releaseA := make(chan struct{})
	var once sync.Once
	cancelA, doneA := startRun(t, qA, "owner-a", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		once.Do(func() { close(startedA) })
		<-releaseA // 不响应 ctx：模拟无法合作中止的挂起执行体
		return nil
	})
	<-startedA
	// 先确认心跳确实跑起来（否则过期判定会退化成「从未续租」）。
	waitFor(t, 2*time.Second, "first heartbeat", func() bool { return store.renewTries() > 0 })

	// 租约过期：A 的心跳续租失败，A 失去租约。
	clock.Advance(2 * lease)
	waitFor(t, 2*time.Second, "owner-a lease lost", func() bool {
		j, ok := store.job(id)
		return ok && j.LeaseExpiresAt != nil && clock.Now().After(*j.LeaseExpiresAt)
	})

	ranB := make(chan struct{})
	var onceB sync.Once
	cancelB, doneB := startRun(t, qB, "owner-b", func(ctx context.Context, j *domain.Job) error {
		rec.add(j)
		onceB.Do(func() { close(ranB) })
		return WithClass(errors.New("owner-b failed"), domain.ErrorCorrupt)
	})
	<-ranB
	waitFor(t, 3*time.Second, "job finished by owner-b", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobFailed
	})

	// A 迟到返回「成功」：旧租约不得覆盖 B 的结果。
	close(releaseA)
	waitFor(t, 2*time.Second, "owner-a drained", func() bool { return rec.count() == 2 })
	stopRun(t, cancelA, doneA)
	stopRun(t, cancelB, doneB)

	job, _ := store.job(id)
	if job.State != domain.JobFailed {
		t.Fatalf("state = %q, want failed (owner-a 的迟到结果不得覆盖 owner-b)", job.State)
	}
	if !strings.Contains(job.LastError, "owner-b failed") {
		t.Fatalf("LastError = %q, want owner-b 的错误", job.LastError)
	}
	if job.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", job.Attempts)
	}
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
	if store.renewTries() == 0 {
		t.Fatal("heartbeat never attempted to renew the lease")
	}
}

// TestFinishSwallowsStaleLease 覆盖「旧租约不得完成任务」的落库侧：
// owner-a 的 Finish 被 CAS 拒绝时不得返回错误（正常竞争），也不得改写 owner-b 的记录。
func TestFinishSwallowsStaleLease(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{})
	ctx := context.Background()

	id, _, err := q.Enqueue(ctx, domain.Job{Kind: domain.JobIngestSource, DedupeKey: "stale"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	repo := &memJobRepo{store: store}
	claimed, err := repo.Claim(ctx, "owner-a", clock.Now(), time.Minute)
	if err != nil {
		t.Fatalf("claim owner-a: %v", err)
	}

	clock.Advance(2 * time.Minute)
	if _, err := repo.RequeueExpired(ctx, clock.Now()); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	if _, err := repo.Claim(ctx, "owner-b", clock.Now(), time.Minute); err != nil {
		t.Fatalf("claim owner-b: %v", err)
	}

	if err := q.finish(ctx, "owner-a", claimed, nil); err != nil {
		t.Fatalf("stale finish err = %v, want nil (CAS 竞争不是故障)", err)
	}
	job, _ := store.job(id)
	if job.State != domain.JobRunning || job.LeaseOwner != "owner-b" {
		t.Fatalf("job = %+v, want owner-b 仍在运行", job)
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

// TestRunJobTimeoutFailsWithoutRetry 钉住"单作业上限"。
//
// 场景：一条合法但巨大的输入把 worker 占住（队列是单 worker 串行；心跳还会一直续租，
// 所以别的 worker 也抢不走）——整条队列队头阻塞。上限到点后用**合作式**取消中止，
// 按 quota 类失败且**不**自动重排（重排只会把队头再堵一个上限周期）。
//
// 断言四件事：慢作业 failed、错误文案点名上限、attempts == 1（没重排）、
// 队列在它之后**继续**执行下一个作业（worker 没被拖死）。
func TestRunJobTimeoutFailsWithoutRetry(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond).
		WithJobTimeout(50 * time.Millisecond)

	slow, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "slow"})
	if err != nil {
		t.Fatalf("enqueue slow: %v", err)
	}
	next, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "next"})
	if err != nil {
		t.Fatalf("enqueue next: %v", err)
	}

	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		if j.DedupeKey == "slow" {
			// 合作式中止：等上下文取消（超时），把取消原因回给队列。
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	waitFor(t, 5*time.Second, "slow failed and next succeeded", func() bool {
		a, okA := store.job(slow)
		b, okB := store.job(next)
		return okA && okB && a.State == domain.JobFailed && b.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job(slow)
	if !strings.Contains(job.LastError, "time limit") {
		t.Fatalf("LastError = %q，应当点名单作业上限（运维要知道去调 YSMCLOSET_JOB_TIMEOUT）", job.LastError)
	}
	if job.Attempts != 1 {
		t.Fatalf("attempts = %d，want 1：超时是输入属性，自动重排只会再堵一个周期", job.Attempts)
	}
	if got := q.JobTimeout(); got != 50*time.Millisecond {
		t.Fatalf("JobTimeout() = %v，want 50ms（doctor 读它展示）", got)
	}
}

// TestRunJobTimeoutZeroDisablesLimit 确认 0 = 不设上限（默认行为不变）。
func TestRunJobTimeoutZeroDisablesLimit(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond).
		WithJobTimeout(0)
	if q.JobTimeout() != 0 {
		t.Fatalf("JobTimeout() = %v, want 0", q.JobTimeout())
	}

	job, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "slow"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		// 比上限（若误设成 50ms）长得多的"合法慢作业"：不该被杀。
		select {
		case <-time.After(150 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	waitFor(t, 5*time.Second, "slow job succeeded", func() bool {
		j, ok := store.job(job)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)
}

func TestHeartbeatRetriesAfterTransientRenewError(t *testing.T) {
	store := newMemStore()
	store.renewErrs = []error{errors.New("temporary lock wait")}
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{}).
		WithLease(30 * time.Millisecond).
		WithIdleInterval(time.Millisecond)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, DedupeKey: "hb-transient"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	release := make(chan struct{})
	entered := make(chan struct{})
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	<-entered
	waitFor(t, 3*time.Second, "heartbeat recovers after transient error", func() bool {
		renew, _ := store.stats()
		return renew >= 1 && store.renewTries() >= 2
	})
	close(release)
	waitFor(t, 2*time.Second, "job succeeded", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)
}

func TestRunInnerTransientDeadlineDoesNotTriggerJobTimeout(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{}).
		WithLease(2 * time.Second).
		WithIdleInterval(time.Millisecond).
		WithJobTimeout(5 * time.Second)

	id, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobIngestSource, DedupeKey: "inner-deadline"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	rec := &recorder{}
	cancel, done := startRun(t, q, "owner-a", func(ctx context.Context, j *domain.Job) error {
		if rec.add(j) == 1 {
			// handler 内部子调用的短超时（并非单作业上限触发），应按暂态错误正常重试。
			return WithClass(context.DeadlineExceeded, domain.ErrorTransient)
		}
		return nil
	})
	waitFor(t, 3*time.Second, "job succeeded on retry", func() bool {
		j, ok := store.job(id)
		return ok && j.State == domain.JobSucceeded
	})
	stopRun(t, cancel, done)

	job, _ := store.job(id)
	if job.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", job.Attempts)
	}
}

func TestTruncatePreservesValidUTF8(t *testing.T) {
	longCN := strings.Repeat("中文错误日志", 100)
	got := truncate(longCN, maxLastError)
	if len(got) > maxLastError {
		t.Fatalf("len(got) = %d, want <= %d", len(got), maxLastError)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncate produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…(truncated)") {
		t.Fatalf("missing truncated suffix: %q", got)
	}
}
