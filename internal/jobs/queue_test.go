package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func newTestQueue(store *memStore, clock *fakeClock, ids *seqIDs) *Queue {
	return New(store, clock, ids)
}

func TestEnqueueDefaults(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	ids := &seqIDs{}
	q := newTestQueue(store, clock, ids)

	id, created, err := q.Enqueue(context.Background(), domain.Job{
		Kind:    domain.JobScanRoot,
		Payload: `{"rootId":"r1"}`,
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if !created || id == "" {
		t.Fatalf("created = %v, id = %q", created, id)
	}
	job, ok := store.job(id)
	if !ok {
		t.Fatalf("job %q not stored", id)
	}
	if job.State != domain.JobQueued {
		t.Fatalf("state = %q, want queued", job.State)
	}
	if job.Attempts != 0 {
		t.Fatalf("attempts = %d, want 0", job.Attempts)
	}
	if !job.CreatedAt.Equal(clock.Now()) || !job.UpdatedAt.Equal(clock.Now()) {
		t.Fatalf("timestamps = %v/%v, want %v", job.CreatedAt, job.UpdatedAt, clock.Now())
	}
	if job.DedupeKey == "" {
		t.Fatal("DedupeKey not derived from kind+payload")
	}
}

func TestEnqueueDedupeWhileActive(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{})
	ctx := context.Background()
	spec := domain.Job{Kind: domain.JobIngestSource, DedupeKey: "source-1|1|adapter-v1|ir-v1"}

	first, created, err := q.Enqueue(ctx, spec)
	if err != nil || !created {
		t.Fatalf("first enqueue = (%q, %v, %v)", first, created, err)
	}
	second, created, err := q.Enqueue(ctx, spec)
	if err != nil {
		t.Fatalf("second enqueue: %v", err)
	}
	if created || second != first {
		t.Fatalf("duplicate enqueue = (%q, %v), want (%q, false)", second, created, first)
	}
	if store.count() != 1 {
		t.Fatalf("job count = %d, want 1", store.count())
	}

	// 作业进入终态后，同一键可以再次入队（升级适配器后重新入队）。
	repo := &memJobRepo{store: store}
	if _, err := repo.Claim(ctx, "owner", clock.Now(), time.Minute); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := repo.Finish(ctx, first, "owner", domain.JobSucceeded, "", clock.Now()); err != nil {
		t.Fatalf("finish: %v", err)
	}
	third, created, err := q.Enqueue(ctx, spec)
	if err != nil || !created {
		t.Fatalf("re-enqueue after finish = (%q, %v, %v)", third, created, err)
	}
	if third == first {
		t.Fatal("re-enqueue reused the finished job ID")
	}
}

func TestEnqueueValidation(t *testing.T) {
	store := newMemStore()
	q := newTestQueue(store, newFakeClock(), &seqIDs{})

	if _, _, err := q.Enqueue(context.Background(), domain.Job{}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("missing kind err = %v, want ErrValidation", err)
	}
	if _, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot, State: domain.JobSucceeded}); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("non-queued state err = %v, want ErrValidation", err)
	}
	if store.count() != 0 {
		t.Fatalf("job count = %d, want 0", store.count())
	}
}

func TestEnqueueWithoutStore(t *testing.T) {
	q := New(nil, nil, nil)
	if _, _, err := q.Enqueue(context.Background(), domain.Job{Kind: domain.JobScanRoot}); err == nil {
		t.Fatal("Enqueue succeeded without a store")
	}
	if err := q.Run(context.Background(), "owner", func(context.Context, *domain.Job) error { return nil }); err == nil {
		t.Fatal("Run succeeded without a store")
	}
}

func TestErrorClassification(t *testing.T) {
	base := errors.New("boom")
	wrapped := WithClass(base, domain.ErrorTransient)
	if got := ClassOf(wrapped); got != domain.ErrorTransient {
		t.Fatalf("ClassOf = %q, want transient", got)
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("WithClass must keep the cause reachable via errors.Is")
	}
	if got := ClassOf(base); got != "" {
		t.Fatalf("ClassOf(unclassified) = %q, want empty", got)
	}
	if got := ClassOf(nil); got != "" {
		t.Fatalf("ClassOf(nil) = %q, want empty", got)
	}
	if WithClass(nil, domain.ErrorTransient) != nil {
		t.Fatal("WithClass(nil) must return nil")
	}

	// 更深层包装也要能被识别。
	deep := errors.Join(WithClass(base, domain.ErrorCorrupt), errors.New("other"))
	if got := ClassOf(deep); got != domain.ErrorCorrupt {
		t.Fatalf("ClassOf(joined) = %q, want corrupt", got)
	}

	// 外层分类优先。
	outer := WithClass(WithClass(base, domain.ErrorTransient), domain.ErrorQuota)
	if got := ClassOf(outer); got != domain.ErrorQuota {
		t.Fatalf("ClassOf(outer) = %q, want quota", got)
	}
	if !errors.Is(outer, base) {
		t.Fatal("nested classification lost the cause")
	}
}

func TestOptionsClamp(t *testing.T) {
	q := New(newMemStore(), newFakeClock(), &seqIDs{}).
		WithLease(-time.Second).
		WithIdleInterval(-time.Second).
		WithRetryPolicy(domain.RetryPolicy{MaxAttempts: -1})
	if q.lease <= 0 {
		t.Fatalf("lease = %v, want positive default", q.lease)
	}
	if q.idle <= 0 {
		t.Fatalf("idle = %v, want positive default", q.idle)
	}
	if q.policy.MaxAttempts != domain.DefaultRetryPolicy.MaxAttempts {
		t.Fatalf("MaxAttempts = %d, want default %d", q.policy.MaxAttempts, domain.DefaultRetryPolicy.MaxAttempts)
	}
}

func TestEnqueueTxUsesCallerTransaction(t *testing.T) {
	store := newMemStore()
	clock := newFakeClock()
	q := newTestQueue(store, clock, &seqIDs{})
	ctx := context.Background()

	var (
		id      domain.JobID
		created bool
	)
	err := store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		var err error
		id, created, err = q.EnqueueTx(ctx, tx, domain.Job{
			Kind:      domain.JobIngestSource,
			DedupeKey: "source-1|1|adapter-v1|ir-v1",
			Payload:   `{"sourceId":"source-1","generation":1}`,
		})
		return err
	})
	if err != nil || !created || id == "" {
		t.Fatalf("EnqueueTx = (%q, %v, %v)", id, created, err)
	}
	job, ok := store.job(id)
	if !ok {
		t.Fatalf("job %q not stored", id)
	}
	if job.State != domain.JobQueued || job.CreatedAt.IsZero() || !job.UpdatedAt.Equal(clock.Now()) {
		t.Fatalf("job defaults not applied: %+v", job)
	}

	if _, _, err := q.EnqueueTx(ctx, nil, domain.Job{Kind: domain.JobScanRoot}); err == nil {
		t.Fatal("EnqueueTx accepted a nil transaction")
	}
}
