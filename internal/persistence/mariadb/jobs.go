package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// jobRepo 是持久队列。租约为 compare-and-set 语义：旧 owner 不得完成任务。
type jobRepo struct{ q querier }

// jobColumns 不含生成列 dedupe_active。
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
// 去重依赖 jobs.dedupe_active 生成列上的唯一键：并发入队由唯一键裁决，不依赖
// 「先查后插」的竞态窗口。
//
// 方言差异：驱动开启了 ClientFoundRows，INSERT ... ON DUPLICATE KEY UPDATE 的
// affected rows 无法再区分「插入」与「已存在」，因此这里用普通 INSERT + 捕获 1062，
// 命中唯一键后再回查既有活动作业（锁定读，避免 REPEATABLE READ 快照看不到刚提交的行）。
func (r *jobRepo) Enqueue(ctx context.Context, j domain.Job) (domain.JobID, bool, error) {
	if j.ID == "" {
		return "", false, fmt.Errorf("mariadb: job id is required")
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

	_, err := r.q.ExecContext(ctx,
		`INSERT INTO jobs (id, kind, dedupe_key, state, attempts, lease_owner, lease_expires_at,
		                   payload, last_error, created_at, updated_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, '', NULL, ?, '', ?, ?, NULL)`,
		j.ID, string(j.Kind), j.DedupeKey, string(state), j.Attempts,
		j.Payload, micro(createdAt), micro(updatedAt))
	if err == nil {
		return j.ID, true, nil
	}
	if !isDuplicateKey(err) {
		return "", false, fmt.Errorf("mariadb: enqueue job %s: %w", j.ID, err)
	}

	// 空 dedupe_key 不该参与去重（生成列在这些行上取 NULL），因此冲突只能来自主键。
	if j.DedupeKey == "" {
		return "", false, fmt.Errorf("mariadb: enqueue job %s: duplicate job id", j.ID)
	}
	var existing domain.JobID
	if err := r.q.QueryRowContext(ctx,
		`SELECT id FROM jobs WHERE dedupe_key = ? AND state IN ('queued', 'running')
		 ORDER BY created_at ASC, id ASC LIMIT 1 FOR UPDATE`, j.DedupeKey).Scan(&existing); err != nil {
		if errNotFound(err) {
			return "", false, fmt.Errorf("mariadb: dedupe lookup for %q found no active job", j.DedupeKey)
		}
		return "", false, fmt.Errorf("mariadb: dedupe lookup for %q: %w", j.DedupeKey, err)
	}
	return existing, false, nil
}

// Claim 领取一个可执行作业：优先 queued，其次租约已过期的 running。
// 队列为空返回 domain.ErrNotFound（调用方据此进入空闲循环）。
//
// 方言差异（与 sqlite 版的关键区别）：sqlite 用「一条 SELECT 挑最优 + 一条 CAS UPDATE」，
// 因为单连接天然串行。MariaDB 上这条 SELECT 必须是锁定读，否则两个 worker 会同时选中
// 同一行；但**带 ORDER BY CASE 的锁定读会扫描并锁住整张表**（InnoDB 锁住所有被检查的行），
// 于是 SKIP LOCKED 会让其他 worker 一行都看不到。
//
// 因此这里拆成两条各自能走索引、能在 LIMIT 1 处停下的锁定读：
//   - queued：ORDER BY created_at, id —— 走 idx_jobs_state_created；
//   - 租约过期的 running：ORDER BY lease_expires_at, id —— 走 idx_jobs_state_lease。
//
// 顺序语义与 sqlite 的「queued 优先，同类按 created_at ASC」一致，唯一差别是过期
// running 之间按租约到期时间而不是创建时间排序（两者都是「最久未推进的优先」，
// 且只有走到索引才能避免全表锁定）。
//
// 取到候选后再做一次 CAS 更新作为兜底：万一行在锁定读之后被别的路径改掉，
// 返回 domain.ErrPreconditionFailed 而不是把不一致的作业交出去。
func (r *jobRepo) Claim(ctx context.Context, owner string, now time.Time, lease time.Duration) (*domain.Job, error) {
	if owner == "" {
		return nil, fmt.Errorf("mariadb: claim requires a lease owner")
	}
	id, err := r.pickClaimable(ctx, micro(now))
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("mariadb: claim job: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("mariadb: claim job: %w", err)
	}
	if n == 0 {
		return nil, domain.ErrPreconditionFailed
	}
	return r.Get(ctx, id)
}

// pickClaimable 选出下一个可领取的作业 id（锁定读 + SKIP LOCKED，只锁住被选中的那一行）。
func (r *jobRepo) pickClaimable(ctx context.Context, nowMicro int64) (domain.JobID, error) {
	var id domain.JobID
	err := r.q.QueryRowContext(ctx,
		`SELECT id FROM jobs WHERE state = 'queued'
		 ORDER BY created_at ASC, id ASC LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errNotFound(err) {
		return "", fmt.Errorf("mariadb: claim job: %w", err)
	}
	err = r.q.QueryRowContext(ctx,
		`SELECT id FROM jobs WHERE state = 'running' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?
		 ORDER BY lease_expires_at ASC, id ASC LIMIT 1 FOR UPDATE SKIP LOCKED`, nowMicro).Scan(&id)
	if err == nil {
		return id, nil
	}
	if errNotFound(err) {
		return "", domain.ErrNotFound
	}
	return "", fmt.Errorf("mariadb: claim job: %w", err)
}

// Renew 续租：仅当前 owner 且租约未过期时有效。
func (r *jobRepo) Renew(ctx context.Context, id domain.JobID, owner string, now time.Time, lease time.Duration) error {
	res, err := r.q.ExecContext(ctx,
		`UPDATE jobs SET lease_expires_at = ?, updated_at = ?
		 WHERE id = ? AND lease_owner = ? AND state = 'running'
		   AND (lease_expires_at IS NULL OR lease_expires_at >= ?)`,
		micro(now.Add(lease)), micro(now), id, owner, micro(now))
	if err != nil {
		return fmt.Errorf("mariadb: renew job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mariadb: renew job %s: %w", id, err)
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
// （设计稿 §5.1「暂态错误最多重试三次」），重排时释放租约、不写 finished_at、
// 保留 attempts。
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
		return fmt.Errorf("mariadb: finish job %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("mariadb: finish job %s: %w", id, err)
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
		return nil, fmt.Errorf("mariadb: job by id: %w", err)
	}
	return job, nil
}

// ListByState 按入队顺序返回一页作业。
func (r *jobRepo) ListByState(ctx context.Context, state domain.JobState, limit int) ([]domain.Job, error) {
	rows, err := r.q.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM jobs WHERE state = ? ORDER BY created_at ASC, id ASC LIMIT ?`,
		string(state), normalizeLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("mariadb: list jobs: %w", err)
	}
	defer rows.Close()
	out := []domain.Job{}
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan job: %w", err)
		}
		out = append(out, *job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate jobs: %w", err)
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
		return 0, fmt.Errorf("mariadb: requeue expired jobs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mariadb: requeue expired jobs: %w", err)
	}
	return n, nil
}
