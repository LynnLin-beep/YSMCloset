// Package jobs 是持久作业队列：租约、心跳、重试、恢复与去重。
//
// 设计约束（设计稿 §5.1）：
//   - 持久状态 queued/running/succeeded/failed/canceled；去重键由调用方给出
//     （如 (source_id,generation,adapter_version,ir_version)）。
//   - 租约过期可重领；旧租约不得完成任务（Finish 以 owner 做 CAS）。
//   - 仅「暂态错误且 attempts < 3」自动重排（domain.DefaultRetryPolicy），
//     其余错误直接 failed。错误分类必须显式声明（WithClass）；未分类视为不可重试，
//     以免把损坏/不支持/超配额包装成无限重试。
//   - 本包只依赖存储端口，不解析资产、不访问文件系统。
package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 默认参数。
const (
	// DefaultLease 是默认租期；心跳间隔为其 1/3。
	DefaultLease = 30 * time.Second
	// DefaultIdleInterval 是空闲轮询间隔（Claim 未取到作业时）。
	DefaultIdleInterval = 250 * time.Millisecond
	// maxLastError 限制写入存储的错误文本长度，避免超长诊断撑大作业表。
	maxLastError = 512
	// jobIDPrefix 是作业 ID 前缀。
	jobIDPrefix = "job"
)

// Queue 是持久作业队列。可由多个 worker 共享同一 Store，用不同 owner 区分。
type Queue struct {
	store  app.Store
	clock  app.Clock
	ids    app.IDGen
	lease  time.Duration
	idle   time.Duration
	policy domain.RetryPolicy
	// jobTimeout 是单作业的执行上限（0 = 不设上限）。
	//
	// 为什么需要它：作业队列在单进程里是**一个** worker 串行执行。一条"合法但巨大"的输入
	// （例如一个 512 MiB 的包）会让解码长时间占着 worker，而心跳会一直续期租约，
	// 于是别的 worker 也抢不走——整条队列队头阻塞，扫描与入库一起排队。
	jobTimeout time.Duration
}

// New 构造队列。时钟或 ID 生成器为 nil 时使用内置实现。
func New(store app.Store, clock app.Clock, ids app.IDGen) *Queue {
	if clock == nil {
		clock = systemClock{}
	}
	if ids == nil {
		ids = randomIDs{}
	}
	return &Queue{
		store:  store,
		clock:  clock,
		ids:    ids,
		lease:  DefaultLease,
		idle:   DefaultIdleInterval,
		policy: domain.DefaultRetryPolicy,
	}
}

// WithLease 覆盖租期（心跳间隔取租期的 1/3）；非正值忽略。
//
// 必须在调用 Run 之前设置：Run 期间修改会造成数据竞争。
func (q *Queue) WithLease(d time.Duration) *Queue {
	if d > 0 {
		q.lease = d
	}
	return q
}

// WithIdleInterval 覆盖空闲轮询间隔；非正值忽略。设置时机同上。
func (q *Queue) WithIdleInterval(d time.Duration) *Queue {
	if d > 0 {
		q.idle = d
	}
	return q
}

// WithRetryPolicy 覆盖重试口径；MaxAttempts <= 0 时保留默认值。设置时机同上。
func (q *Queue) WithRetryPolicy(p domain.RetryPolicy) *Queue {
	if p.MaxAttempts > 0 {
		q.policy = p
	}
	return q
}

// Enqueue 入队一个作业。
//
// 行为：
//   - Kind 必填；State 只能留空（按 queued 处理）或显式 queued。
//   - ID 留空时用 ids.NewID 生成，CreatedAt 留空时取当前时钟。
//   - DedupeKey 留空时按 kind+payload 派生，避免同参数的重复扫描请求堆积；
//     需要更细的键（如含 generation）时由调用方显式给出。
//   - 返回队列提供的 created=false 表示同键作业仍在排队/运行，未新建。
func (q *Queue) Enqueue(ctx context.Context, spec domain.Job) (domain.JobID, bool, error) {
	job, err := q.prepare(ctx, spec)
	if err != nil {
		return "", false, err
	}
	var (
		id      domain.JobID
		created bool
	)
	err = q.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		var err error
		id, created, err = tx.Jobs().Enqueue(ctx, job)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return id, created, nil
}

// EnqueueTx 与 Enqueue 规则相同，但在调用方提供的的事务内执行。
//
// 用于「登记来源」与「入队 ingest」必须原子提交的场景（scanner 的 IngestEnqueuer
// 适配器即通过本方法实现），避免来源已登记而作业丢失的中断窗口。
func (q *Queue) EnqueueTx(ctx context.Context, tx app.Tx, spec domain.Job) (domain.JobID, bool, error) {
	if tx == nil {
		return "", false, errors.New("jobs: nil transaction")
	}
	job, err := q.prepare(ctx, spec)
	if err != nil {
		return "", false, err
	}
	return tx.Jobs().Enqueue(ctx, job)
}

// prepare 校验并补全作业字段（ID、状态、去重键、时间戳）。
func (q *Queue) prepare(ctx context.Context, spec domain.Job) (domain.Job, error) {
	if q == nil || q.store == nil {
		return domain.Job{}, errors.New("jobs: missing store dependency")
	}
	if spec.Kind == "" {
		return domain.Job{}, domain.NewValidation(domain.FieldError{Field: "kind", Reason: "required"})
	}
	if spec.State != "" && spec.State != domain.JobQueued {
		return domain.Job{}, domain.NewValidation(domain.FieldError{Field: "state", Reason: "enqueue only accepts queued"})
	}

	now := domain.Time(q.clock.Now())
	job := spec
	if job.ID == "" {
		job.ID = domain.JobID(q.ids.NewID(jobIDPrefix))
	}
	job.State = domain.JobQueued
	if job.DedupeKey == "" {
		job.DedupeKey = defaultDedupeKey(spec.Kind, spec.Payload)
	}
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	job.UpdatedAt = now
	return job, nil
}

// WithJobTimeout 设置单作业的执行上限；0 表示不设上限（默认）。设置时机同 WithLease。
//
// 超时按 **quota** 类失败、不自动重排：输入本身决定了它会再超时一次，自动重排只会
// 把队头再堵一个上限周期。要放宽就调 YSMCLOSET_JOB_TIMEOUT 或排查该来源。
func (q *Queue) WithJobTimeout(d time.Duration) *Queue {
	if q == nil {
		return q
	}
	if d < 0 {
		d = 0
	}
	q.jobTimeout = d
	return q
}

// JobTimeout 返回当前生效的单作业上限（0 = 不设上限），供 doctor 展示。
func (q *Queue) JobTimeout() time.Duration {
	if q == nil {
		return 0
	}
	return q.jobTimeout
}

// defaultDedupeKey 用不可打印分隔符拼接 kind 与 payload，避免字段边界歧义。
func defaultDedupeKey(kind domain.JobKind, payload string) string {
	return string(kind) + "\x1f" + payload
}

// ClassifiedError 给错误附加领域分类，供 Queue 判断是否自动重排。
type ClassifiedError struct {
	class domain.ErrorClass
	err   error
}

// Error 实现 error。
func (e *ClassifiedError) Error() string { return e.err.Error() }

// Unwrap 让 errors.Is/As 穿透到原因（含 domain 哨兵错误）。
func (e *ClassifiedError) Unwrap() error { return e.err }

// Class 返回分类。
func (e *ClassifiedError) Class() domain.ErrorClass { return e.class }

// WithClass 把 err 标记为给定分类；err 为 nil 时返回 nil。
func WithClass(err error, class domain.ErrorClass) error {
	if err == nil {
		return nil
	}
	return &ClassifiedError{class: class, err: err}
}

// ClassOf 返回 err 携带的分类；未分类返回空串（按「不重试」处理）。
//
// 外层分类优先，与错误包装顺序一致。
func ClassOf(err error) domain.ErrorClass {
	var classified *ClassifiedError
	if errors.As(err, &classified) {
		return classified.class
	}
	return ""
}

// truncate 在 UTF-8 字符边界上按字节上限截断错误文本（避免写入无界诊断或破坏多字节字符）。
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const suffix = "…(truncated)"
	cut := limit - len(suffix)
	if cut <= 0 {
		return suffix
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

// systemClock 是默认时钟。
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// randomIDs 是默认 ID 生成器。
type randomIDs struct{}

func (randomIDs) NewID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机源不可用时生成可预测 ID 比失败更危险（作业 ID 出现在管理面）。
		panic("jobs: crypto/rand unavailable: " + err.Error())
	}
	if prefix == "" {
		return hex.EncodeToString(b[:])
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}
