package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// jobRepo 是持久队列。租约为 compare-and-set 语义：旧 owner 不得完成任务。
type jobRepo struct{ q querier }

const jobColumns = `id, kind, dedupe_key, state, attempts, lease_owner, lease_expires_at,
	payload, last_error, created_at, updated_at, finished_at`

func scanJob(s scanner) (*domain.Job, error) {
	var (
		j                domain.Job
		leaseExpires     sql.NullInt64
		created, updated int64
		finished         sql.NullInt64
	)
	if err := s.Scan(&j.ID, &j.Kind, &j.DedupeKey, &j.State, &j.Attempts, &j.LeaseOwner,
		&leaseExpires, &j.Payload, &j.LastError, &created, &updated, &finished); err != nil {
		return nil, err
	}
	j.LeaseExpiresAt = timeFromNull(leaseExpires)
	j.CreatedAt = fromMicro(created)
	j.UpdatedAt = fromMicro(updated)
	j.FinishedAt = timeFromNull(finished)
	return &j, nil
}

// Enqueue 入队；同 dedupe_key 的 queued/running 作业已存在时返回既有 ID 且 created=false。
//
// 去重依赖 migrations/0001 的 idx_jobs_dedupe_active 部分唯一索引：并发入队由
// SQLite 的唯一约束裁决，不依赖"先查后插"的竞态窗口。
func (r *jobRepo) Enqueue(ctx context.Context, j domain.Job) (domain.JobID, bool, error) {
	if j.ID == "" {
		return "", false, fmt.Errorf("sqlite: job id is required")
	}
	state := j.State
	if state == "" {
		state = domain.JobQueued
	}
	createdAt := j.CreatedAt
	if createdAt.IsZero() {
		createdAt = j.UpdatedAt
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := j.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}

	res, err := r.q.ExecContext(ctx,
		`INSERT INTO jobs (id, kind, dedupe_key, state, attempts, lease_owner, lease_expires_at,
		                   payload, last_error, created_at, updated_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, '', NULL, ?, '', ?, ?, NULL)
		 ON CONFLICT (dedupe_key) WHERE state IN ('queued', 'running') AND dedupe_key <> '' DO NOTHING`,
		j.ID, string(j.Kind), j.DedupeKey, string(state), j.Attempts,
		j.Payload, micro(createdAt), micro(updatedAt))
	if err != nil {
		return "", false, fmt.Errorf("sqlite: enqueue job %s: %w", j.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", false, fmt.Errorf("sqlite: enqueue job %s: %w", j.ID, err)
	}
	if n > 0 {
		return j.ID, true, nil
	}

	// 去重命中：返回既有的活动作业 ID。
	var existing domain.JobID
	if err := r.q.QueryRowContext(ctx,
		`SELECT id FROM jobs WHERE dedupe_key = ? AND state IN ('queued', 'running')
		 ORDER BY created_at ASC, id ASC LIMIT 1`, j.DedupeKey).Scan(&existing); err != nil {
		if errNotFound(err) {
			return "", false, fmt.Errorf("sqlite: dedupe lookup for %q found no active job", j.DedupeKey)
		}
		return "", false, fmt.Errorf("sqlite: dedupe lookup for %q: %w", j.DedupeKey, err)
	}
	return existing, false, nil
}

// Claim 领取一个可执行作业：优先 queued，其次租约已过期的 running。
// 队列为空返回 domain.ErrNotFound（调用方据此进入空闲循环）。
func (r *jobRepo) Claim(ctx context.Context, owner string, now time.Time, lease time.Duration) (*domain.Job, error) {
	if owner == "" {
		return nil, fmt.Errorf("sqlite: claim requires a lease owner")
	}
	var id domain.JobID
	err := r.q.QueryRowContext(ctx,
		`SELECT id FROM jobs
		 WHERE state = 'queued'
		    OR (state = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?)
		 ORDER BY CASE state WHEN 'queued' THEN 0 ELSE 1 END, created_at ASC, id ASC
		 LIMIT 1`, micro(now)).Scan(&id)
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: claim job: %w", err)
	}

	// CAS：只有仍处于 queued，或 running 且租约已过期的行才能被本次 claim 抢到。
	res, err := r.q.ExecContext(ctx,
		`UPDATE jobs
		 SET state = 'running', lease_owner = ?, lease_expires_at = ?,
		     attempts = attempts + 1, updated_at = ?
		 WHERE id = ?
		   AND (state = 'queued'
		        OR (state = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?))`,
		owner, micro(now.Add(lease)), micro(now), id, micro(now))
	if err != nil {
		return nil, fmt.Errorf("sqlite: claim job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("sqlite: claim job: %w", err)
	}
	if n == 0 {
		return nil, domain.ErrPreconditionFailed
	}
	return r.Get(ctx, id)
}

// Renew 续租：仅当前 owner 且租约未过期时有效。
func (r *jobRepo) Renew(ctx context.Context, id domain.JobID, owner string, now time.Time, lease time.Duration) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE jobs SET lease_expires_at = ?, updated_at = ?
		 WHERE id = ? AND lease_owner = ? AND state = 'running'
		   AND (lease_expires_at IS NULL OR lease_expires_at >= ?)`,
		micro(now.Add(lease)), micro(now), id, owner, micro(now))
	if err != nil {
		return fmt.Errorf("sqlite: renew job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: renew job %s: %w", id, err)
	}
	if n == 0 {
		return domain.ErrPreconditionFailed
	}
	return nil
}

// Finish 结束作业：`WHERE id=? AND lease_owner=?` 的 CAS，影响 0 行返回
// domain.ErrPreconditionFailed（旧租约不得完成任务）。
//
// state 允许 succeeded/failed/canceled 与 queued：后者用于暂态错误重排
// （设计稿 §5.1「暂态错误最多重试三次」），重排时释放租约但保留 attempts。
func (r *jobRepo) Finish(ctx context.Context, id domain.JobID, owner string, state domain.JobState, lastError string, now time.Time) error {
	var (
		res sql.Result
		err error
	)
	switch state {
	case domain.JobSucceeded, domain.JobFailed, domain.JobCanceled:
		res, err = r.q.ExecContext(ctx,
			`UPDATE jobs SET state = ?, last_error = ?, lease_owner = '', lease_expires_at = NULL,
			                 updated_at = ?, finished_at = ?
			 WHERE id = ? AND lease_owner = ? AND state = 'running'`,
			string(state), lastError, micro(now), micro(now), id, owner)
	case domain.JobQueued:
		res, err = r.q.ExecContext(ctx,
			`UPDATE jobs SET state = 'queued', last_error = ?, lease_owner = '', lease_expires_at = NULL,
			                 updated_at = ?, finished_at = NULL
			 WHERE id = ? AND lease_owner = ? AND state = 'running'`,
			lastError, micro(now), id, owner)
	default:
		return domain.NewValidation(domain.FieldError{Field: "state", Reason: "unsupported terminal job state"})
	}
	if err != nil {
		return fmt.Errorf("sqlite: finish job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: finish job %s: %w", id, err)
	}
	if n == 0 {
		return domain.ErrPreconditionFailed
	}
	return nil
}

// Get 按 ID 取作业。
func (r *jobRepo) Get(ctx context.Context, id domain.JobID) (*domain.Job, error) {
	job, err := scanJob(r.q.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
	if err != nil {
		if errNotFound(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("sqlite: job by id: %w", err)
	}
	return job, nil
}

// ListByState 按入队顺序返回一页作业。
func (r *jobRepo) ListByState(ctx context.Context, state domain.JobState, limit int) ([]domain.Job, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE state = ? ORDER BY created_at ASC, id ASC LIMIT ?`,
		string(state), normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("sqlite: list jobs: %w", err)
	}
	defer rows.Close()
	out := []domain.Job{}
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: scan job: %w", err)
		}
		out = append(out, *job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate jobs: %w", err)
	}
	return out, nil
}

// RequeueExpired 把租约过期且 running 的作业重新排队（进程崩溃后的恢复路径）。
func (r *jobRepo) RequeueExpired(ctx context.Context, now time.Time) (int64, error) {
	res, err := r.q.ExecContext(ctx,
		`UPDATE jobs SET state = 'queued', lease_owner = '', lease_expires_at = NULL, updated_at = ?
		 WHERE state = 'running' AND (lease_expires_at IS NULL OR lease_expires_at <= ?)`,
		micro(now), micro(now))
	if err != nil {
		return 0, fmt.Errorf("sqlite: requeue expired jobs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: requeue expired jobs: %w", err)
	}
	return n, nil
}
