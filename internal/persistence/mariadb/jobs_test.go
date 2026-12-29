package mariadb

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func enqueueJob(t *testing.T, db *DB, j domain.Job) (domain.JobID, bool) {
	t.Helper()
	var (
		id      domain.JobID
		created bool
	)
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		id, created, err = tx.Jobs().Enqueue(ctx, j)
		return err
	})
	if err != nil {
		t.Fatalf("Enqueue(%s): %v", j.ID, err)
	}
	return id, created
}

func claimJob(t *testing.T, db *DB, owner string, now time.Time, lease time.Duration) *domain.Job {
	t.Helper()
	var job *domain.Job
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		job, err = tx.Jobs().Claim(ctx, owner, now, lease)
		return err
	})
	if err != nil {
		t.Fatalf("Claim(%s): %v", owner, err)
	}
	return job
}

func withJobs(t *testing.T, db *DB, fn func(ctx context.Context, repo app.JobRepo) error) error {
	t.Helper()
	return withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return fn(ctx, tx.Jobs())
	})
}

func jobFor(id domain.JobID, dedupe string, at time.Time) domain.Job {
	return domain.Job{
		ID:        id,
		Kind:      domain.JobScanRoot,
		DedupeKey: dedupe,
		State:     domain.JobQueued,
		Payload:   `{"rootId":"root"}`,
		CreatedAt: at,
		UpdatedAt: at,
	}
}

func TestEnqueueDeduplicatesActiveJobs(t *testing.T) {
	db := openTestDB(t)

	first, created := enqueueJob(t, db, jobFor("job-1", "scan:root", testNow))
	if !created || first != "job-1" {
		t.Fatalf("first enqueue = (%s, %v), want (job-1, true)", first, created)
	}

	// 同 dedupe_key 的 queued 作业存在时不得再插入（去重由 dedupe_active 唯一键裁决）。
	again, created := enqueueJob(t, db, jobFor("job-2", "scan:root", testNow))
	if created {
		t.Fatal("duplicate enqueue created a new job")
	}
	if again != "job-1" {
		t.Fatalf("duplicate enqueue returned %s, want job-1", again)
	}

	// 领走并结束该作业后，同一 dedupe_key 可以再次入队。
	job := claimJob(t, db, "owner-1", testNow, time.Minute)
	if job.ID != "job-1" {
		t.Fatalf("claimed %s, want job-1", job.ID)
	}
	if err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-1", domain.JobSucceeded, "", testNow.Add(time.Second))
	}); err != nil {
		t.Fatalf("finish job-1: %v", err)
	}
	reused, created := enqueueJob(t, db, jobFor("job-2", "scan:root", testNow.Add(time.Minute)))
	if !created || reused != "job-2" {
		t.Fatalf("re-enqueue after finish = (%s, %v), want (job-2, true)", reused, created)
	}

	// 空 dedupe_key 不去重（生成列在这些行上取 NULL，唯一键不生效）。
	if _, created := enqueueJob(t, db, jobFor("job-3", "", testNow)); !created {
		t.Fatal("job without dedupe key was deduplicated")
	}
	if _, created := enqueueJob(t, db, jobFor("job-4", "", testNow)); !created {
		t.Fatal("second job without dedupe key was deduplicated")
	}

	// 重复的主键 id 必须报错（surlite 侧是主键冲突；这里同样不能静默去重）。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, _, err := tx.Jobs().Enqueue(ctx, jobFor("job-3", "", testNow))
		return err
	})
	if err == nil {
		t.Fatal("duplicate job id with an empty dedupe key did not fail")
	}
}

func TestEnqueueDedupIsAtomicUnderConcurrency(t *testing.T) {
	db := openTestDB(t)

	const workers = 8
	var wg sync.WaitGroup
	type result struct {
		id      domain.JobID
		created bool
		err     error
	}
	results := make(chan result, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r result
			r.err = db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
				id, created, err := tx.Jobs().Enqueue(ctx,
					jobFor(domain.JobID("job-"+string(rune('a'+i))), "scan:root", testNow))
				r.id, r.created = id, created
				return err
			})
			results <- r
		}(i)
	}
	wg.Wait()
	close(results)

	var (
		createdCount int
		ids          = map[domain.JobID]bool{}
	)
	for r := range results {
		if r.err != nil {
			t.Fatalf("concurrent enqueue: %v", r.err)
		}
		if r.created {
			createdCount++
		}
		ids[r.id] = true
	}
	if createdCount != 1 {
		t.Fatalf("created = %d, want exactly 1 across %d concurrent enqueues", createdCount, workers)
	}
	if len(ids) != 1 {
		t.Fatalf("distinct ids = %v, want a single deduped job", ids)
	}
}

func getJob(t *testing.T, db *DB, id domain.JobID) (*domain.Job, error) {
	t.Helper()
	var job *domain.Job
	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		var err error
		job, err = repo.Get(ctx, id)
		return err
	})
	return job, err
}

func TestClaimLeaseExpiryAndStaleOwner(t *testing.T) {
	db := openTestDB(t)
	enqueueJob(t, db, jobFor("job-1", "scan:root", testNow))

	first := claimJob(t, db, "owner-a", testNow, time.Minute)
	if first.ID != "job-1" || first.State != domain.JobRunning {
		t.Fatalf("claimed = %+v, want job-1 running", first)
	}
	if first.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", first.Attempts)
	}
	if first.LeaseExpiresAt == nil || !first.LeaseExpiresAt.Equal(testNow.Add(time.Minute)) {
		t.Fatalf("lease expiry = %v, want %v", first.LeaseExpiresAt, testNow.Add(time.Minute))
	}

	// 旧 owner 不得完成别人领走的作业。
	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-b", domain.JobSucceeded, "", testNow)
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("stale owner finish err = %v, want ErrPreconditionFailed", err)
	}

	// 租约未过期时另一个 owner 不能领走。
	var second *domain.Job
	err = withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		var err error
		second, err = repo.Claim(ctx, "owner-b", testNow.Add(30*time.Second), time.Minute)
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) || second != nil {
		t.Fatalf("claim before expiry = (%v, %v), want (nil, ErrNotFound)", second, err)
	}

	// 租约过期后可被另一 owner 重领，attempts 递增。
	reclaimed := claimJob(t, db, "owner-b", testNow.Add(2*time.Minute), time.Minute)
	if reclaimed.ID != "job-1" || reclaimed.Attempts != 2 {
		t.Fatalf("reclaimed = %+v, want job-1 with attempts 2", reclaimed)
	}

	// 旧 owner 既不能续租也不能完成。
	err = withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Renew(ctx, "job-1", "owner-a", testNow.Add(2*time.Minute), time.Minute)
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("stale renew err = %v, want ErrPreconditionFailed", err)
	}
	err = withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-a", domain.JobSucceeded, "", testNow.Add(2*time.Minute))
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("stale finish after reclaim err = %v, want ErrPreconditionFailed", err)
	}

	if err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Renew(ctx, "job-1", "owner-b", testNow.Add(2*time.Minute), 5*time.Minute)
	}); err != nil {
		t.Fatalf("renew by current owner: %v", err)
	}

	renewed, err := getJob(t, db, "job-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if renewed.LeaseExpiresAt == nil || !renewed.LeaseExpiresAt.Equal(testNow.Add(7*time.Minute)) {
		t.Fatalf("renewed lease = %v, want %v", renewed.LeaseExpiresAt, testNow.Add(7*time.Minute))
	}

	if err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-b", domain.JobSucceeded, "", testNow.Add(3*time.Minute))
	}); err != nil {
		t.Fatalf("finish by current owner: %v", err)
	}
	done, err := getJob(t, db, "job-1")
	if err != nil {
		t.Fatalf("get after finish: %v", err)
	}
	if done.State != domain.JobSucceeded {
		t.Fatalf("state = %s, want succeeded", done.State)
	}
	if done.FinishedAt == nil {
		t.Fatal("finished_at not set")
	}
	// 完成的作业不再持有租约。
	if done.LeaseOwner != "" || done.LeaseExpiresAt != nil {
		t.Fatalf("finished job still holds a lease: %+v", done)
	}
}

func TestFinishUnclaimedJobFailsPrecondition(t *testing.T) {
	db := openTestDB(t)
	enqueueJob(t, db, jobFor("job-1", "scan:root", testNow))

	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "", domain.JobSucceeded, "", testNow)
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("finish unclaimed err = %v, want ErrPreconditionFailed", err)
	}
}

func TestFinishCanRequeueForRetry(t *testing.T) {
	db := openTestDB(t)
	enqueueJob(t, db, jobFor("job-1", "scan:root", testNow))
	claimJob(t, db, "owner-a", testNow, time.Minute)

	// 暂态错误重排：Finish(queued) 释放租约、不写 finished_at，作业可再次被领取。
	if err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-a", domain.JobQueued, "transient failure", testNow.Add(time.Second))
	}); err != nil {
		t.Fatalf("requeue via Finish: %v", err)
	}
	job, err := getJob(t, db, "job-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if job.State != domain.JobQueued || job.LeaseOwner != "" || job.LastError != "transient failure" {
		t.Fatalf("requeued job = %+v, want queued without lease", job)
	}
	if job.FinishedAt != nil {
		t.Fatalf("requeued job has finished_at = %v, want NULL", job.FinishedAt)
	}

	reclaimed := claimJob(t, db, "owner-b", testNow.Add(2*time.Second), time.Minute)
	if reclaimed.ID != "job-1" || reclaimed.Attempts != 2 {
		t.Fatalf("reclaimed = %+v, want attempts 2", reclaimed)
	}

	// 不支持的终态必须是验证错误（不是静默成功）。
	err = withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		return repo.Finish(ctx, "job-1", "owner-b", domain.JobRunning, "", testNow)
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("finish with running err = %v, want ErrValidation", err)
	}
}

func TestRequeueExpired(t *testing.T) {
	db := openTestDB(t)
	enqueueJob(t, db, jobFor("job-1", "scan:root", testNow))
	enqueueJob(t, db, jobFor("job-2", "scan:other", testNow))
	claimJob(t, db, "owner-a", testNow, time.Minute)

	var n int64
	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		var err error
		n, err = repo.RequeueExpired(ctx, testNow.Add(2*time.Minute))
		return err
	})
	if err != nil {
		t.Fatalf("RequeueExpired: %v", err)
	}
	if n != 1 {
		t.Fatalf("requeued = %d, want 1", n)
	}
	queued, err := withJobsList(t, db, domain.JobQueued)
	if err != nil {
		t.Fatalf("list queued: %v", err)
	}
	if len(queued) != 2 {
		t.Fatalf("queued jobs = %d, want 2", len(queued))
	}
}

func withJobsList(t *testing.T, db *DB, state domain.JobState) ([]domain.Job, error) {
	t.Helper()
	var out []domain.Job
	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		var err error
		out, err = repo.ListByState(ctx, state, 10)
		return err
	})
	return out, err
}

func TestClaimEmptyQueue(t *testing.T) {
	db := openTestDB(t)
	var job *domain.Job
	err := withJobs(t, db, func(ctx context.Context, repo app.JobRepo) error {
		var err error
		job, err = repo.Claim(ctx, "owner-a", testNow, time.Minute)
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("claim empty err = %v, want ErrNotFound", err)
	}
	if job != nil {
		t.Fatalf("claim empty returned %+v", job)
	}
}

// TestClaimIsExclusiveUnderConcurrency 验证并发 worker 不会领到同一个作业
// （MariaDB 侧靠 SELECT ... FOR UPDATE SKIP LOCKED + CAS）。
func TestClaimIsExclusiveUnderConcurrency(t *testing.T) {
	db := openTestDB(t)
	for i := 0; i < 4; i++ {
		enqueueJob(t, db, jobFor(domain.JobID("job-"+string(rune('a'+i))), "scan:"+string(rune('a'+i)), testNow))
	}

	const workers = 4
	var wg sync.WaitGroup
	claimed := make(chan domain.JobID, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
				job, err := tx.Jobs().Claim(ctx, "owner-"+string(rune('a'+i)), testNow, time.Minute)
				if err != nil {
					return err
				}
				claimed <- job.ID
				return nil
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(claimed)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent claim: %v", err)
	}
	seen := map[domain.JobID]bool{}
	for id := range claimed {
		if seen[id] {
			t.Fatalf("job %s was claimed twice", id)
		}
		seen[id] = true
	}
	if len(seen) != workers {
		t.Fatalf("claimed %d distinct jobs, want %d", len(seen), workers)
	}
}
