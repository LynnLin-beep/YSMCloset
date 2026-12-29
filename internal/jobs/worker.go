package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Run 是该 owner 的工作循环：Claim → 心跳 Renew（租期 1/3）→ 执行 → Finish。
//
// 语义：
//   - 空闲时（无排队作业）调用 RequeueExpired 回收过期租约；若回收成功则立即重试 Claim，
//     否则等待 idle 间隔。
//   - 执行中的 panic 被捕获并转为 failed（错误文本含 "panic:"），不会拖垮进程。
//   - 只有「分类为暂态且 attempts < 3」的错误自动重排（重新置为 queued），其余直接 failed。
//   - 租约丢失（CAS 失败）或进程正在退出时不 Finish：作业保持 running，
//     等租约过期后被其他 worker 重领，避免旧租约覆盖别人的结果。
//   - ctx 取消即正常结束并返回 nil；只有存储层故障才返回 error（由调用方决定是否重启 worker）。
func (q *Queue) Run(ctx context.Context, owner string, fn func(context.Context, *domain.Job) error) error {
	if q == nil || q.store == nil {
		return errors.New("jobs: missing store dependency")
	}
	if owner == "" {
		return errors.New("jobs: empty owner")
	}
	if fn == nil {
		return errors.New("jobs: nil job handler")
	}

	for {
		if ctx.Err() != nil {
			return nil
		}

		job, err := q.claim(ctx, owner)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			// 空闲：先回收过期租约（崩溃 worker 的残留），再退避等待。
			requeued, err := q.requeueExpired(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if requeued > 0 {
				continue
			}
			if !q.wait(ctx) {
				return nil
			}
			continue
		}

		if err := q.runOne(ctx, owner, job, fn); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

// claim 领取一个作业；没有可领作业时返回 domain.ErrNotFound。
func (q *Queue) claim(ctx context.Context, owner string) (*domain.Job, error) {
	var job *domain.Job
	err := q.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		j, err := tx.Jobs().Claim(ctx, owner, domain.Time(q.clock.Now()), q.lease)
		if err != nil {
			return err
		}
		job = j
		return nil
	})
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, domain.ErrNotFound
	}
	return job, nil
}

// requeueExpired 把租约过期的 running 作业重新排队。
func (q *Queue) requeueExpired(ctx context.Context) (int64, error) {
	var n int64
	err := q.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		var err error
		n, err = tx.Jobs().RequeueExpired(ctx, domain.Time(q.clock.Now()))
		return err
	})
	return n, err
}

// renew 续租；租约已被别人接管时返回 domain.ErrPreconditionFailed。
func (q *Queue) renew(ctx context.Context, owner string, id domain.JobID) error {
	return q.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Jobs().Renew(ctx, id, owner, domain.Time(q.clock.Now()), q.lease)
	})
}

// wait 等待空闲间隔；ctx 取消时返回 false。
func (q *Queue) wait(ctx context.Context) bool {
	if q.idle <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(q.idle)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// runOne 执行一个已领取的作业，并按结果落最终状态。
func (q *Queue) runOne(ctx context.Context, owner string, job *domain.Job, fn func(context.Context, *domain.Job) error) error {
	// 先加"单作业上限"，再加可取消层：两层都在时，超时取消与租约丢失取消都能合作式中止。
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if q.jobTimeout > 0 {
		var cancelTimeout context.CancelFunc
		jobCtx, cancelTimeout = context.WithTimeout(jobCtx, q.jobTimeout)
		defer cancelTimeout()
	}

	var leaseLost atomic.Bool
	heartbeatDone := make(chan struct{})
	go q.heartbeat(jobCtx, owner, job.ID, cancel, &leaseLost, heartbeatDone)

	runErr := safeCall(jobCtx, job, fn)
	// 超时是"这个输入太重/解码卡住"，不是暂态故障：归到 quota 类，**不**自动重排
	// （重排只会把队头再堵一个上限周期）。必须以 jobCtx 自身超时为准：
	// 既避免 handler 内部短超时（可重试）被误判为单作业上限，也避免 handler 吞掉
	// DeadlineExceeded 包装链后漏判单作业上限。父 ctx 未取消时才算超时——否则那是退出信号。
	if q.jobTimeout > 0 && ctx.Err() == nil && runErr != nil && errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
		runErr = WithClass(&jobTimeoutError{limit: q.jobTimeout}, domain.ErrorQuota)
	}

	cancel()
	<-heartbeatDone

	if leaseLost.Load() || ctx.Err() != nil {
		// 租约已丢失或进程正在退出：不 Finish，交给租约过期后的重领（设计稿 §5.1）。
		return nil
	}
	return q.finish(ctx, owner, job, runErr)
}

// jobTimeoutError 表示作业超过单作业上限（见 Queue.SetJobTimeout）。
type jobTimeoutError struct{ limit time.Duration }

func (e *jobTimeoutError) Error() string {
	return fmt.Sprintf("job exceeded time limit %s (tune YSMCLOSET_JOB_TIMEOUT or investigate this source)", e.limit)
}

func (e *jobTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// safeCall 执行作业并捕获 panic；panic 转为不可重试的失败原因。
func safeCall(ctx context.Context, job *domain.Job, fn func(context.Context, *domain.Job) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &panicError{value: r}
		}
	}()
	return fn(ctx, job)
}

// panicError 表示作业处理器 panic。按非暂态处理：不自动重排，避免毒丸作业反复崩溃。
type panicError struct{ value any }

func (e *panicError) Error() string { return fmt.Sprintf("panic: %v", e.value) }

// finish 写入终态；重试口径见 domain.RetryPolicy。
func (q *Queue) finish(ctx context.Context, owner string, job *domain.Job, runErr error) error {
	now := domain.Time(q.clock.Now())

	state := domain.JobSucceeded
	lastError := ""
	if runErr != nil {
		if q.policy.Retryable(job.Attempts, ClassOf(runErr)) {
			state = domain.JobQueued
		} else {
			state = domain.JobFailed
		}
		lastError = truncate(runErr.Error(), maxLastError)
	}

	err := q.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Jobs().Finish(ctx, job.ID, owner, state, lastError, now)
	})
	if err != nil && errors.Is(err, domain.ErrPreconditionFailed) {
		// 租约在 Finish 之前刚被接管：结果作废，不覆盖新 owner。属于正常竞争，不是故障。
		return nil
	}
	return err
}

// heartbeat 以租期 1/3 为间隔续租；租约丢失时取消执行上下文（合作式中止）。
func (q *Queue) heartbeat(ctx context.Context, owner string, id domain.JobID, cancel context.CancelFunc, lost *atomic.Bool, done chan<- struct{}) {
	defer close(done)

	interval := q.lease / 3
	if interval <= 0 {
		interval = time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := q.renew(ctx, owner, id)
			if err == nil {
				continue
			}
			if errors.Is(err, domain.ErrPreconditionFailed) {
				// 旧租约不得完成任务：立刻中止本次执行。
				lost.Store(true)
				cancel()
				return
			}
			if ctx.Err() != nil {
				return
			}
			// 存储层暂态故障（如锁等待或瞬断）不终止心跳协程，留待下一拍继续尝试续租。
			continue
		}
	}
}
