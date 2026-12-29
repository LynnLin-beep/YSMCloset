package jobs

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// memStore 是 jobs 测试用的内存持久层，只实现 JobRepo。
//
// 其余仓储由内嵌 nil 的 app.Tx 占位（调用即 panic），以证明队列没有越界使用
// 不属于它的仓储。锁粒度放在每个方法上，WithTx 不再额外加锁（避免重入死锁）。
type memStore struct {
	mu            sync.Mutex
	jobs          map[domain.JobID]*domain.Job
	order         []domain.JobID
	renewCalls    int
	renewAttempts int
	requeueCalls  int
	claimErr      error
	renewErrs     []error
}

func newMemStore() *memStore {
	return &memStore{jobs: map[domain.JobID]*domain.Job{}}
}

func (s *memStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	return fn(ctx, &memTx{store: s})
}

func (s *memStore) Close() error { return nil }

type memTx struct {
	app.Tx
	store *memStore
}

func (t *memTx) Jobs() app.JobRepo { return &memJobRepo{store: t.store} }

// job 返回作业副本，供测试断言。
func (s *memStore) job(id domain.JobID) (domain.Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return domain.Job{}, false
	}
	return *j, true
}

func (s *memStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs)
}

func (s *memStore) ids() []domain.JobID {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.JobID, len(s.order))
	copy(out, s.order)
	return out
}

func (s *memStore) stats() (renew, requeue int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewCalls, s.requeueCalls
}

// renewTries 返回续租尝试次数（含失败尝试）。
func (s *memStore) renewTries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewAttempts
}

// seedRunning 直接插入一条租约已过期的 running 作业，模拟进程被杀后的残留。
func (s *memStore) seedRunning(j domain.Job, owner string, expiredAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := j
	if cp.State == "" {
		cp.State = domain.JobRunning
	}
	cp.LeaseOwner = owner
	exp := expiredAt
	cp.LeaseExpiresAt = &exp
	s.jobs[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
}

type memJobRepo struct{ store *memStore }

func (r *memJobRepo) Enqueue(ctx context.Context, j domain.Job) (domain.JobID, bool, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.DedupeKey != "" {
		for _, id := range s.order {
			cur := s.jobs[id]
			if cur.DedupeKey == j.DedupeKey && (cur.State == domain.JobQueued || cur.State == domain.JobRunning) {
				return cur.ID, false, nil
			}
		}
	}
	cp := j
	if cp.State == "" {
		cp.State = domain.JobQueued
	}
	s.jobs[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
	return cp.ID, true, nil
}

func (r *memJobRepo) Claim(ctx context.Context, owner string, now time.Time, lease time.Duration) (*domain.Job, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State != domain.JobQueued {
			continue
		}
		j.State = domain.JobRunning
		j.Attempts++
		j.LeaseOwner = owner
		expires := now.Add(lease)
		j.LeaseExpiresAt = &expires
		j.UpdatedAt = now
		cp := *j
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}

func (r *memJobRepo) Renew(ctx context.Context, id domain.JobID, owner string, now time.Time, lease time.Duration) error {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewAttempts++
	if len(s.renewErrs) > 0 {
		err := s.renewErrs[0]
		s.renewErrs = s.renewErrs[1:]
		if err != nil {
			return err
		}
	}
	j, ok := s.jobs[id]
	if !ok || j.State != domain.JobRunning || j.LeaseOwner != owner {
		return domain.ErrPreconditionFailed
	}
	if j.LeaseExpiresAt != nil && !now.Before(*j.LeaseExpiresAt) {
		// 租约已过期：续租必须失败，否则被杀进程会永久持有作业。
		return domain.ErrPreconditionFailed
	}
	expires := now.Add(lease)
	j.LeaseExpiresAt = &expires
	j.UpdatedAt = now
	s.renewCalls++
	return nil
}

func (r *memJobRepo) Finish(ctx context.Context, id domain.JobID, owner string, state domain.JobState, lastError string, now time.Time) error {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok || j.LeaseOwner != owner || j.State != domain.JobRunning {
		return domain.ErrPreconditionFailed
	}
	j.State = state
	j.LastError = lastError
	j.UpdatedAt = now
	j.LeaseOwner = ""
	j.LeaseExpiresAt = nil
	if state == domain.JobSucceeded || state == domain.JobFailed || state == domain.JobCanceled {
		finished := now
		j.FinishedAt = &finished
	} else {
		j.FinishedAt = nil
	}
	return nil
}

func (r *memJobRepo) Get(ctx context.Context, id domain.JobID) (*domain.Job, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *j
	return &cp, nil
}

func (r *memJobRepo) ListByState(ctx context.Context, state domain.JobState, limit int) ([]domain.Job, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Job{}
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State != state {
			continue
		}
		out = append(out, *j)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *memJobRepo) RequeueExpired(ctx context.Context, now time.Time) (int64, error) {
	s := r.store
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, id := range s.order {
		j := s.jobs[id]
		if j.State != domain.JobRunning || j.LeaseExpiresAt == nil {
			continue
		}
		if now.Before(*j.LeaseExpiresAt) {
			continue
		}
		j.State = domain.JobQueued
		j.LeaseOwner = ""
		j.LeaseExpiresAt = nil
		j.UpdatedAt = now
		n++
	}
	s.requeueCalls++
	return n, nil
}

// fakeClock 是可推进的测试时钟。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// seqIDs 是确定性的 app.IDGen。
type seqIDs struct {
	mu sync.Mutex
	n  int
}

func (g *seqIDs) NewID(prefix string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	return fmt.Sprintf("%s-%d", prefix, g.n)
}
