// Package scanner 实现可信根目录的对账：受限遍历、变更检测、候选来源登记。
//
// 设计约束（设计稿 §5.1 / §5.3）：
//   - 遍历以受信目录句柄为锚（os.OpenRoot），拒绝符号链接/junction、UNC/绝对路径、
//     条目穿越与规范化冲突（含大小写）；目录深度上限 16。
//   - 快速比较 (kind,size,mtime)，发现变化才计算摘要：文件用 SHA-256，
//     目录用「按规范相对路径排序后的条目摘要」。
//   - 只有 Complete=true 的完整对账才允许调用 MarkMissingNotSeen；
//     任何遍历异常都使 Complete=false 且不标记 missing（临时不可读 ≠ 删除）。
//   - 命中候选包目录后不对其子资产重复登记。
//   - 本包不解析资产、不判定格式，也不写模型/版本表；候选取舍由 deps 注入。
package scanner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Mode 是对账模式。
type Mode string

const (
	// ModeFull 是全量对账：为新增/变化的候选计算内容摘要（默认模式）。
	ModeFull Mode = "full"
	// ModeQuick 是快速对账：跳过文件内容 SHA-256（最贵的一步），文件变化只按
	// (kind,size,mtime) 判定；目录仍计算条目摘要，因此包目录内部的深层变化不会漏检。
	// 未被文件摘要证伪的变化交给 ingest 作业重算（watcher 触发的周期对账用）。
	ModeQuick Mode = "quick"
)

// Valid 报告模式是否为已知取值。
func (m Mode) Valid() bool { return m == ModeFull || m == ModeQuick }

// ErrRootDisabled 表示根目录已被管理员停用，不应继续对账。
var ErrRootDisabled = errors.New("scanner: root disabled")

// IngestEnqueuer 决定候选来源是否入队 ingest 作业。
//
// 实现由组合根注入（lead 在 internal/app 里用 jobs.Queue 适配）；扫描器本身不
// 构造 Job，也不假设去重键。tx 保证「登记来源」与「入队作业」在同一事务提交。
// 返回 created=false 表示同键作业已存在（幂等重扫不会重复入队）。
type IngestEnqueuer interface {
	EnqueueIngest(ctx context.Context, tx app.Tx, src domain.Source) (domain.JobID, bool, error)
}

// IngestFunc 把普通函数适配为 IngestEnqueuer。
type IngestFunc func(ctx context.Context, tx app.Tx, src domain.Source) (domain.JobID, bool, error)

// EnqueueIngest 实现 IngestEnqueuer。
func (f IngestFunc) EnqueueIngest(ctx context.Context, tx app.Tx, src domain.Source) (domain.JobID, bool, error) {
	return f(ctx, tx, src)
}

// Deps 是扫描器依赖。Store 必需，其余可留零值。
type Deps struct {
	Store app.Store
	// Clock 是可注入时钟；nil 时使用系统时钟。
	Clock app.Clock
	// IDs 生成来源 ID；nil 时使用内置 crypto/rand 生成器。
	IDs app.IDGen
	// Ingest 决定是否入队 ingest 作业；nil 时只登记来源、不入队。
	Ingest IngestEnqueuer
	// MaxDepth 覆盖目录深度上限；0 使用默认值 16。
	MaxDepth int
}

// Scanner 执行单个根目录的对账。
//
// 同一个 Scanner 对不同根可并发；对同一个根则按根串行（见 acquireRoot）——
// scan_generation 用「写事务内 max+1」推导，只有保证同一根的对账互斥，两个并发
// 对账才不可能拿到同一代次。
type Scanner struct {
	store    app.Store
	clock    app.Clock
	ids      app.IDGen
	ingest   IngestEnqueuer
	maxDepth int
	locks    rootLocks
}

// New 构造扫描器。
func New(deps Deps) *Scanner {
	clock := deps.Clock
	if clock == nil {
		clock = systemClock{}
	}
	ids := deps.IDs
	if ids == nil {
		ids = randomIDs{}
	}
	maxDepth := deps.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultMaxDepth
	}
	return &Scanner{
		store:    deps.Store,
		clock:    clock,
		ids:      ids,
		ingest:   deps.Ingest,
		maxDepth: maxDepth,
	}
}

// Reconcile 对账一个根目录。
//
// 流程：读取根配置与已有来源（只读快照）→ 无事务遍历并计算摘要 → 单事务写入
// 候选与缺失状态。把遍历放在事务外，避免长事务占用 SQLite 单写者。
//
// 同一个根的并发调用会被串行化（rootLocks）；不同根可并行。scan_generation 在
// 写事务内用 max(scan_generation)+1 推导，因此串行化 + 单写者保证同根代次唯一递增。
//
// 错误口径：
//   - 根不存在（domain.ErrNotFound）、已停用（ErrRootDisabled）、无法打开、
//     事务失败 → 返回 error，报告不完整；
//   - 遍历期的异常（符号链接、大小写冲突、超深、不可读）不返回 error，
//     只体现在 Complete/Errors/Diagnostics 上，并且不标记 missing。
func (s *Scanner) Reconcile(ctx context.Context, rootID domain.RootID, mode Mode) (domain.ScanReport, error) {
	rep := domain.ScanReport{RootID: rootID}
	if s == nil || s.store == nil {
		return rep, errors.New("scanner: missing store dependency")
	}
	if mode == "" {
		mode = ModeFull
	}
	if !mode.Valid() {
		return rep, domain.NewValidation(domain.FieldError{Field: "mode", Reason: "unknown mode"})
	}
	if err := ctx.Err(); err != nil {
		return rep, err
	}

	// 同一根的对账必须串行：scan_generation 由「写事务内 max+1」推导，
	// 并发两路同根对账否则可能算出同一代次。
	release, err := s.locks.acquire(ctx, rootID)
	if err != nil {
		return rep, err
	}
	defer release()
	started := s.clock.Now()

	root, err := s.loadRoot(ctx, rootID)
	if err != nil {
		return rep, err
	}
	if !root.Enabled {
		return rep, ErrRootDisabled
	}

	handle, err := os.OpenRoot(root.Path)
	if err != nil {
		return rep, fmt.Errorf("scanner: cannot open configured root: %w", sanitizePathErr(err))
	}
	defer handle.Close()

	w := &walker{ctx: ctx, root: handle, mode: mode, maxDepth: s.maxDepth}
	inv := w.walk()

	rep.Complete = inv.complete
	rep.Errors = inv.errors
	rep.Diagnostics = inv.diagnostics

	if err := s.write(ctx, rootID, inv, &rep); err != nil {
		// 事务已回滚：计数不可信，只保留完整性与诊断供排障。
		rep.Complete = false
		rep.ScanGeneration = 0
		rep.Candidates, rep.Added, rep.Changed, rep.Unchanged, rep.Missing = 0, 0, 0, 0, 0
		return rep, err
	}

	rep.Duration = s.clock.Now().Sub(started)
	return rep, nil
}

// loadRoot 读取根配置。
func (s *Scanner) loadRoot(ctx context.Context, rootID domain.RootID) (*domain.Root, error) {
	var root *domain.Root
	err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		r, err := tx.Roots().Get(ctx, rootID)
		if err != nil {
			return err
		}
		root = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, domain.ErrNotFound
	}
	return root, nil
}

// write 在单个事务内登记候选、入队 ingest 作业并按完整性标记 missing。
//
// 计数只在回调用**局部**变量累加，提交成功后再写进 rep：WithTx 遇 1213/1205 会整段
// 重跑回调（见 mariadb.WithTx），直接累加调用方持有的 rep 会把同一轮对账数两遍
// （3 个新增来源被报成 6 个）。局部变量随每次尝试重置，重跑后只等于一次的量。
func (s *Scanner) write(ctx context.Context, rootID domain.RootID, inv inventory, rep *domain.ScanReport) error {
	// 每次事务尝试的计数都在回调内新建：WithTx 重跑时它必须从零开始，
	// 否则上一次尝试的数会被带进下一次（正好翻倍）。
	var counts scanCounts
	err := s.store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		counts = scanCounts{}
		now := domain.Time(s.clock.Now())

		sources, err := tx.Sources().ListByRoot(ctx, rootID)
		if err != nil {
			return err
		}
		index := make(map[string]domain.Source, len(sources))
		counts.gen = 1
		for _, src := range sources {
			index[src.RelPath] = src
			if src.ScanGeneration+1 > counts.gen {
				counts.gen = src.ScanGeneration + 1
			}
		}

		// 逐来源的新增/变化在这里只登记并入队 ingest，**不** bump 目录代次：
		// 一次对账可能有 50k 个候选，ingest 随后要逐个来源发布；若在发布路径上
		// 逐条 BumpCatalog，settings 的同一行会被 50k 次 UPDATE 打成热点。
		// 逐来源**新增/变化**不在这里 bump：ingest 随后对每个来源落 state 变更
		// （SetState 在事务内 bump 目录代次），所以真正改变可见集的那一步自带失效。
		// 这里若也 bump，一次 50k 候选的对账会在同一个 settings 行上做 50k 次 UPDATE，
		// 而锁被外层事务整笔持有（设计稿 §10.4）。
		for _, cand := range inv.candidates {
			prev, seen := index[cand.relPath]
			switch {
			case !seen:
				saved, err := tx.Sources().Upsert(ctx, domain.Source{
					ID:             domain.SourceID(s.ids.NewID("source")),
					RootID:         rootID,
					RelPath:        cand.relPath,
					FileKind:       cand.kind,
					SizeBytes:      cand.size,
					MTimeNS:        cand.mtimeNS,
					ContentDigest:  cand.digest,
					Generation:     1,
					Status:         domain.SourcePending,
					ScanGeneration: counts.gen,
					CreatedAt:      now,
					UpdatedAt:      now,
				})
				if err != nil {
					return err
				}
				counts.added++
				counts.candidates++
				if err := s.enqueueIngest(ctx, tx, saved); err != nil {
					return err
				}

			case quickIdentityEqual(prev, cand) && digestMatches(prev, cand):
				// 未变化：只推进 scan_generation，让本轮对账把它视为「已见」。
				prev.ScanGeneration = counts.gen
				if prev.Status == domain.SourceMissing {
					prev.Status = domain.SourceActive // 重新出现
				}
				if _, err := tx.Sources().Upsert(ctx, prev); err != nil {
					return err
				}
				counts.unchanged++

			default:
				// 变化：递增输入代次，回到待审；快速模式保留旧摘要交给 ingest 重算。
				digest := cand.digest
				if digest == "" {
					digest = prev.ContentDigest
				}
				next := prev
				next.FileKind = cand.kind
				next.SizeBytes = cand.size
				next.MTimeNS = cand.mtimeNS
				next.ContentDigest = digest
				next.Generation = prev.Generation + 1
				next.Status = domain.SourcePending
				next.ScanGeneration = counts.gen
				next.UpdatedAt = now
				saved, err := tx.Sources().Upsert(ctx, next)
				if err != nil {
					return err
				}
				counts.changed++
				counts.candidates++
				if err := s.enqueueIngest(ctx, tx, saved); err != nil {
					return err
				}
			}
		}

		// 只有完整成功的遍历才允许把未见来源标记为 missing（设计稿 §5.1）。
		if inv.complete {
			n, err := tx.Sources().MarkMissingNotSeen(ctx, rootID, counts.gen, now)
			if err != nil {
				return err
			}
			counts.missing = int(n)
			// 来源状态刚刚可能从 active 变成 missing（文件被删/改名），或从 missing
			// 恢复成 active（重新出现）—— 两者都改变可见集的形状，所以要在**同一个
			// 事务内**递增目录代次，让旧游标与分面/计数缓存（键含 catalogEpoch）失效
			// （设计稿 §10.4）。
			//
			// 只在完整对账这条路径上 bump：Complete=false 表示遍历异常（符号链接、
			// 大小写冲突、超深、不可读），这一轮一条 missing 都没标，视图未变；周期性
			// 对账若在不完整时也 bump，缓存会被整片打掉（白白回源）。
			//
			// bump 的错误必须上抛：写失败时整笔事务回滚，绝不能留下「来源已标 missing、
			// 代次却没变」的窗口。
			if err := tx.Settings().BumpCatalog(ctx, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 提交成功才把这一轮的数写进报告：失败批次已回滚，它的计数不属于结果。
	rep.ScanGeneration = counts.gen
	rep.Added = counts.added
	rep.Candidates = counts.candidates
	rep.Changed = counts.changed
	rep.Unchanged = counts.unchanged
	rep.Missing = counts.missing
	return nil
}

func (s *Scanner) enqueueIngest(ctx context.Context, tx app.Tx, src *domain.Source) error {
	if s.ingest == nil || src == nil {
		return nil
	}
	_, _, err := s.ingest.EnqueueIngest(ctx, tx, *src)
	return err
}

// quickIdentityEqual 实现设计稿 §5.1 的快速比较：类型、大小、mtime。
func quickIdentityEqual(prev domain.Source, cand candidate) bool {
	return prev.FileKind == cand.kind && prev.SizeBytes == cand.size && prev.MTimeNS == cand.mtimeNS
}

// digestMatches 报告本轮摘要是否与已登记摘要一致。
//
// cand.digest 为空表示本轮没有新摘要（快速模式，或文件超限/不可读）：此时只以
// 快速比较为准。反之若已登记摘要为空（上一轮是快速扫描），本轮算出摘要即视为
// 变化，以便把内容摘要补齐。
func digestMatches(prev domain.Source, cand candidate) bool {
	if cand.digest == "" {
		return true
	}
	return prev.ContentDigest == cand.digest
}

// sanitizePathErr 去掉 os 错误里的物理路径，避免路径进入日志/HTTP 响应（设计稿 §5.3）。
func sanitizePathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	return err
}

// systemClock 是默认时钟。
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// randomIDs 是默认 ID 生成器：crypto/rand，不透明。
type randomIDs struct{}

func (randomIDs) NewID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败意味着进程环境已不可信；直接 panic 优于生成可预测 ID。
		panic("scanner: crypto/rand unavailable: " + err.Error())
	}
	if prefix == "" {
		return hex.EncodeToString(b[:])
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// rootLocks 是进程内的按根互斥：同一根的对账串行，不同根互不阻塞。
//
// 用带缓冲 channel 而不是 sync.Mutex，是为了支持 ctx 取消（排队中的对账可以被取消）。
// 跨进程互斥仍由调用方保证：扫描作业用根级去重键（如 scan:<rootID>）入队，
// 加上单实例部署 + SQLite 单写者，同根不会有两个对账同时进入写事务。
type rootLocks struct {
	mu    sync.Mutex
	chans map[domain.RootID]chan struct{}
}

// acquire 获取某根的对账权；返回的释放函数必须被调用（通常 defer）。
func (l *rootLocks) acquire(ctx context.Context, rootID domain.RootID) (func(), error) {
	l.mu.Lock()
	if l.chans == nil {
		l.chans = map[domain.RootID]chan struct{}{}
	}
	ch, ok := l.chans[rootID]
	if !ok {
		ch = make(chan struct{}, 1)
		l.chans[rootID] = ch
	}
	l.mu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// scanCounts 是一轮对账在**单次事务尝试**内的计数（含推导出的代次）。
//
// 单独成类型并要求回调开头清零：WithTx 在 1213/1205 时会整段重跑回调，计数若跨尝试
// 累积（或直接累加调用方持有的 rep），同一轮对账就会被数两遍（3 个新增来源报成 6 个）。
type scanCounts struct {
	gen                                            int64
	added, candidates, changed, unchanged, missing int
}
