package scanner

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// stubStore 是 scanner 测试用的内存实现。
//
// 只覆盖 scanner 需要的仓储子集（Roots / Sources / Settings）；其余仓储通过内嵌
// nil 的 app.Tx 占位满足接口，一旦被调用会 panic —— 这正是我们想要的：测试能立刻
// 发现 scanner 越界使用了不属于它的仓储。
type stubStore struct {
	mu             sync.Mutex
	roots          map[domain.RootID]domain.Root
	sources        map[string]domain.Source // key: rootID + "\x00" + relPath
	settings       *stubSettings
	markMissing    int // MarkMissingNotSeen 调用次数
	lastMissingGen int64
	upsertCalls    int
}

func newStubStore() *stubStore {
	return &stubStore{
		roots:    map[domain.RootID]domain.Root{},
		sources:  map[string]domain.Source{},
		settings: &stubSettings{},
	}
}

func sourceKey(rootID domain.RootID, relPath string) string {
	return string(rootID) + "\x00" + relPath
}

func (s *stubStore) addRoot(id domain.RootID, path string, enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roots[id] = domain.Root{ID: id, Path: path, Label: string(id), Enabled: enabled}
}

// AddSource 预置一条来源记录，用于构造“已登记但本轮未见到”的场景。
func (s *stubStore) AddSource(src domain.Source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sources[sourceKey(src.RootID, src.RelPath)] = src
}

func (s *stubStore) sourcesOf(rootID domain.RootID) []domain.Source {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.Source, 0, len(s.sources))
	for _, v := range s.sources {
		if v.RootID == rootID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out
}

func (s *stubStore) source(rootID domain.RootID, relPath string) (domain.Source, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sources[sourceKey(rootID, relPath)]
	return v, ok
}

func (s *stubStore) relPaths(rootID domain.RootID) []string {
	var out []string
	for _, v := range s.sourcesOf(rootID) {
		out = append(out, v.RelPath)
	}
	sort.Strings(out)
	return out
}

// setSourceStatus 直接改写来源状态，用于构造「上轮误标 missing」等场景。
func (s *stubStore) setSourceStatus(rootID domain.RootID, relPath string, status domain.SourceStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sourceKey(rootID, relPath)
	src, ok := s.sources[key]
	if !ok {
		return
	}
	src.Status = status
	s.sources[key] = src
}

func (s *stubStore) markMissingCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markMissing
}

// catalogBumps 返回本 store 上目录代次被递增的次数。
func (s *stubStore) catalogBumps() int { return s.settings.bumpCount() }

func (s *stubStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 内存事务：失败时回滚到进入事务前的快照。目录代次也在快照范围内 ——
	// 代次是靠 UPDATE settings 递增的，事务回滚时它必须一起回滚。
	snapshot := make(map[string]domain.Source, len(s.sources))
	for k, v := range s.sources {
		snapshot[k] = v
	}
	savedBumps := s.settings.bumpCount()
	err := fn(ctx, &stubTx{store: s})
	if err != nil {
		s.sources = snapshot
		s.settings.setBumpCount(savedBumps)
	}
	return err
}

// stubSettings 记录目录代次递增次数（scanner 只用得到 BumpCatalog）。
//
// 另外两个方法显式失败：对账只改来源状态（missing / active），不碰策略；
// 越界调用要立刻显形，而不是返回零值让断言"看起来通过"。
type stubSettings struct {
	mu           sync.Mutex
	catalogBumps int
	policyBumps  int
	// bumpErr 让 BumpCatalog 返回错误，用来验证"代次写失败必须整笔回滚"。
	bumpErr error
}

func (s *stubSettings) Epochs(ctx context.Context) (int64, int64, error) {
	return 0, 0, fmt.Errorf("stub: Epochs must not be called by the scanner")
}

func (s *stubSettings) BumpPolicy(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policyBumps++
	return fmt.Errorf("stub: BumpPolicy must not be called by the scanner")
}

func (s *stubSettings) BumpCatalog(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bumpErr != nil {
		return s.bumpErr
	}
	s.catalogBumps++
	return nil
}

func (s *stubSettings) bumpCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.catalogBumps
}

func (s *stubSettings) setBumpCount(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catalogBumps = n
}

func (s *stubStore) Close() error { return nil }

// stubTx 只实现 Roots / Sources / Settings；其余方法由内嵌 nil 的 app.Tx 提供（调用即 panic）。
type stubTx struct {
	app.Tx
	store *stubStore
}

func (t *stubTx) Roots() app.RootRepo        { return &stubRoots{store: t.store} }
func (t *stubTx) Sources() app.SourceRepo    { return &stubSources{store: t.store} }
func (t *stubTx) Settings() app.SettingsRepo { return t.store.settings }

type stubRoots struct{ store *stubStore }

func (r *stubRoots) Create(ctx context.Context, root domain.Root) error {
	r.store.roots[root.ID] = root
	return nil
}

func (r *stubRoots) Get(ctx context.Context, id domain.RootID) (*domain.Root, error) {
	root, ok := r.store.roots[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := root
	return &cp, nil
}

func (r *stubRoots) List(ctx context.Context) ([]domain.Root, error) {
	out := make([]domain.Root, 0, len(r.store.roots))
	for _, v := range r.store.roots {
		out = append(out, v)
	}
	return out, nil
}

func (r *stubRoots) SetEnabled(ctx context.Context, id domain.RootID, enabled bool) error {
	root, ok := r.store.roots[id]
	if !ok {
		return domain.ErrNotFound
	}
	root.Enabled = enabled
	r.store.roots[id] = root
	return nil
}

// SetDownloadEnabled 只为满足 app.RootRepo 的契约（T2 追加的方法）。
// scanner 不读下载开关（下载是 HTTP 用例的守卫），因此这里只记值、不参与扫描判定。
func (r *stubRoots) SetDownloadEnabled(ctx context.Context, id domain.RootID, enabled bool) error {
	root, ok := r.store.roots[id]
	if !ok {
		return domain.ErrNotFound
	}
	root.DownloadEnabled = enabled
	r.store.roots[id] = root
	return nil
}

type stubSources struct{ store *stubStore }

func (r *stubSources) Get(ctx context.Context, id domain.SourceID) (*domain.Source, error) {
	for _, v := range r.store.sources {
		if v.ID == id {
			cp := v
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *stubSources) ByPath(ctx context.Context, rootID domain.RootID, relPath string) (*domain.Source, error) {
	v, ok := r.store.sources[sourceKey(rootID, relPath)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := v
	return &cp, nil
}

func (r *stubSources) ListByRoot(ctx context.Context, rootID domain.RootID) ([]domain.Source, error) {
	out := make([]domain.Source, 0, len(r.store.sources))
	for _, v := range r.store.sources {
		if v.RootID == rootID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out, nil
}

func (r *stubSources) Upsert(ctx context.Context, s domain.Source) (*domain.Source, error) {
	key := sourceKey(s.RootID, s.RelPath)
	if prev, ok := r.store.sources[key]; ok {
		if s.ID == "" {
			s.ID = prev.ID
		}
		if s.CreatedAt.IsZero() {
			s.CreatedAt = prev.CreatedAt
		}
	}
	if s.ID == "" {
		return nil, fmt.Errorf("stub: Upsert requires an ID for %q", s.RelPath)
	}
	r.store.sources[key] = s
	r.store.upsertCalls++
	cp := s
	return &cp, nil
}

func (r *stubSources) MarkMissingNotSeen(ctx context.Context, rootID domain.RootID, scanGeneration int64, now time.Time) (int64, error) {
	r.store.markMissing++
	r.store.lastMissingGen = scanGeneration
	var n int64
	for key, v := range r.store.sources {
		if v.RootID != rootID || v.Status == domain.SourceMissing {
			continue
		}
		if v.ScanGeneration < scanGeneration {
			v.Status = domain.SourceMissing
			v.UpdatedAt = now
			r.store.sources[key] = v
			n++
		}
	}
	return n, nil
}

func (r *stubSources) SetStatus(ctx context.Context, id domain.SourceID, status domain.SourceStatus, now time.Time) error {
	for key, v := range r.store.sources {
		if v.ID == id {
			v.Status = status
			v.UpdatedAt = now
			r.store.sources[key] = v
			return nil
		}
	}
	return domain.ErrNotFound
}

// recordingIngest 记录 scanner 请求入队的候选。
type recordingIngest struct {
	mu      sync.Mutex
	sources []domain.Source
	err     error
}

func (h *recordingIngest) EnqueueIngest(ctx context.Context, tx app.Tx, src domain.Source) (domain.JobID, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return "", false, h.err
	}
	h.sources = append(h.sources, src)
	return domain.JobID("job-" + string(src.ID)), true, nil
}

func (h *recordingIngest) relPaths() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.sources))
	for _, s := range h.sources {
		out = append(out, s.RelPath)
	}
	sort.Strings(out)
	return out
}

// seqIDs 是确定性的 app.IDGen 测试实现。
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

// SetTrusted 更新内存中的可信标记（测试 stub）。
func (r *stubRoots) SetTrusted(ctx context.Context, id domain.RootID, trusted bool) error {
	root, ok := r.store.roots[id]
	if !ok {
		return domain.ErrNotFound
	}
	root.Trusted = trusted
	r.store.roots[id] = root
	return nil
}

// SetFilenameTags 更新内存中的文件名同步开关（测试 stub）。
func (r *stubRoots) SetFilenameTags(ctx context.Context, id domain.RootID, enabled bool) error {
	root, ok := r.store.roots[id]
	if !ok {
		return domain.ErrNotFound
	}
	root.FilenameTags = enabled
	r.store.roots[id] = root
	return nil
}

// Rename 更新内存中的相对路径（测试 stub）；同根冲突返回 ErrPreconditionFailed。
func (r *stubSources) Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error {
	var (
		found domain.Source
		key   string
	)
	for k, v := range r.store.sources {
		if v.ID == id {
			found, key = v, k
			break
		}
	}
	if key == "" {
		return domain.ErrNotFound
	}
	newKey := sourceKey(found.RootID, newRelPath)
	if _, exists := r.store.sources[newKey]; exists {
		return domain.ErrPreconditionFailed
	}
	delete(r.store.sources, key)
	found.RelPath = newRelPath
	found.UpdatedAt = now
	r.store.sources[newKey] = found
	return nil
}
