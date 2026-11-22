package app

// 本文件是用例层测试的内存假件（只在 _test 里编译）。
//
// 为什么需要假件而不是真适配器：internal/persistence/sqlite 反过来 import 本包
// （app 的端口契约），在 package app 的测试里 import 它就成了循环依赖。
// 因此这里按 ports.go 的**注释契约**复刻必要部分：
//   - 可见性：受限模型只对允许组可见（管理权不带来读取权）；
//   - Versions 的排序与 IsCurrent：version_sort DESC, updated_at DESC, id ASC；
//     真实实现与 ACL 过滤在 T3/T4 的适配器测试里逐条覆盖，这里复刻是为了让用例层
//     "不可见 = 不存在" 的断言有东西可比，而不是断言假件自身。
// 未被本包用例使用的仓储一律返回 nil：任何误用会立刻 panic，而不是静默通过。

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/search"
)

// errFakeNotImplemented 是"端口方法实现了但本包用例不该调用它"的显式信号：
// 让越界使用以错误显形，而不是被一个永远返回零值的桩掩盖（与返回 nil 的整块仓储同旨）。
var errFakeNotImplemented = errors.New("fake: method not implemented")

// ---------------------------------------------------------------------------
// Store / Tx
// ---------------------------------------------------------------------------

type fakeStore struct {
	tx    *fakeTx
	calls int
}

func newFakeStore() *fakeStore {
	s := &fakeStore{}
	s.tx = &fakeTx{
		models:   &fakeModels{byID: map[domain.ModelID]*fakeModel{}},
		groups:   &fakeGroups{byID: map[domain.ModelGroupID]*fakeGroup{}, byKey: map[string]domain.ModelGroupID{}, models: nil},
		sources:  newFakeSources(),
		roots:    newFakeRoots(),
		audit:    &fakeAudit{},
		settings: &fakeSettings{policyEpoch: 7, catalogEpoch: 11},
	}
	s.tx.groups.models = s.tx.models
	return s
}

func (s *fakeStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error {
	s.calls++
	return fn(ctx, s.tx)
}

func (s *fakeStore) Close() error { return nil }

type fakeTx struct {
	models   *fakeModels
	groups   *fakeGroups
	sources  *fakeSources
	roots    *fakeRoots
	audit    *fakeAudit
	settings *fakeSettings
}

// 未使用的仓储返回 nil：本包用例若真的用到，会以 nil panic 暴露，而不是返回空集合
// 让断言"看起来通过"。
func (tx *fakeTx) Identities() IdentityRepo { return nil }
func (tx *fakeTx) Sessions() SessionRepo    { return nil }
func (tx *fakeTx) Models() ModelRepo        { return tx.models }
func (tx *fakeTx) Groups() GroupRepo        { return tx.groups }
func (tx *fakeTx) Revisions() RevisionRepo  { return nil }
func (tx *fakeTx) Tags() TagRepo            { return nil }
func (tx *fakeTx) Policies() PolicyRepo     { return nil }
func (tx *fakeTx) Roots() RootRepo          { return tx.roots }
func (tx *fakeTx) Sources() SourceRepo      { return tx.sources }
func (tx *fakeTx) Jobs() JobRepo            { return nil }
func (tx *fakeTx) Artifacts() ArtifactRepo  { return nil }
func (tx *fakeTx) Audit() AuditRepo         { return tx.audit }
func (tx *fakeTx) Settings() SettingsRepo   { return tx.settings }

// ---------------------------------------------------------------------------
// 模型
// ---------------------------------------------------------------------------

type fakeModel struct {
	id           domain.ModelID
	sourceID     domain.SourceID
	displayName  string
	state        domain.ModelState
	versionLabel string
	versionSort  int64
	updatedAt    time.Time
	rowVersion   int64
	notes        string
	groupID      domain.ModelGroupID
	groupLocked  bool
	// restricted / allowedGroups 表达"该版本挂了只授权给某些组的受限标签"。
	restricted    bool
	allowedGroups []domain.GroupID
}

func (m *fakeModel) visibleTo(p domain.Principal) bool {
	if !m.restricted {
		return true
	}
	for _, g := range m.allowedGroups {
		if p.HasGroup(g) {
			return true
		}
	}
	return false
}

func (m *fakeModel) summary(tags []domain.Tag) domain.ModelSummary {
	return domain.ModelSummary{
		ID:           m.id,
		DisplayName:  m.displayName,
		State:        m.state,
		RowVersion:   m.rowVersion,
		UpdatedAt:    m.updatedAt,
		Tags:         tags,
		VersionLabel: m.versionLabel,
		VersionSort:  m.versionSort,
		Notes:        m.notes,
	}
}

type fakeModels struct {
	byID     map[domain.ModelID]*fakeModel
	lastSpec *domain.SearchSpec
	// nilGet 里的 ID 让 Get 返回 (nil, nil)：用来覆盖用例层对"端口违约"的防御
	// （真实适配器不会这么干，但用例层不该因此解引用崩溃成 500）。
	nilGet map[domain.ModelID]bool

	// 检索桩：分面/总数缓存（设计稿 §10）的用例要能数"回源了几次"、看到"这次带没带
	// 跳过标志"、以及按 spec 造不同结果（含"两次调用返回不同内容"）。
	//
	// 为什么要加锁：单飞用例会并发调 SearchVisible。锁只保护下面的计数与指针，
	// **不包住 hook/结果构造函数**——否则并发用例就没有重叠窗口可等了。
	mu          sync.Mutex
	searchCalls int
	searchSpecs []domain.SearchSpec
	searchHook  func(spec domain.SearchSpec)
	searchMake  func(spec domain.SearchSpec) *domain.SearchResult
}

// searchCallCount 返回 SearchVisible 被调用的次数（= 回源次数）。
func (f *fakeModels) searchCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searchCalls
}

// searchSpecAt 返回第 i 次调用看到的 spec（0 基）。
func (f *fakeModels) searchSpecAt(i int) (domain.SearchSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.searchSpecs) {
		return domain.SearchSpec{}, false
	}
	return f.searchSpecs[i], true
}

// setSearchHook 设置"每次进入 SearchVisible 时"的回调（不持锁调用）。
func (f *fakeModels) setSearchHook(fn func(domain.SearchSpec)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchHook = fn
}

// setSearchMake 设置结果构造器；未设置时返回空结果（既有用例的口径）。
func (f *fakeModels) setSearchMake(fn func(domain.SearchSpec) *domain.SearchResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchMake = fn
}

// add 登记一个版本行；groupID 为空表示它就是自己一组。
func (f *fakeModels) add(m *fakeModel) *fakeModel {
	f.byID[m.id] = m
	return m
}

// groupMembers 返回与 modelID 同组的全部版本（未分组时只有它自己）。
func (f *fakeModels) groupMembers(modelID domain.ModelID) []*fakeModel {
	target := f.byID[modelID]
	if target == nil {
		return nil
	}
	var out []*fakeModel
	for _, m := range f.byID {
		if target.groupID == "" {
			if m.id == target.id {
				out = append(out, m)
			}
			continue
		}
		if m.groupID == target.groupID {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeModels) Get(ctx context.Context, id domain.ModelID) (*domain.Model, error) {
	if f.nilGet[id] {
		return nil, nil
	}
	m := f.byID[id]
	if m == nil {
		return nil, domain.ErrNotFound
	}
	return &domain.Model{
		ID:          m.id,
		SourceID:    m.sourceID,
		DisplayName: m.displayName,
		State:       m.state,
		RowVersion:  m.rowVersion,
		CreatedAt:   m.updatedAt,
		UpdatedAt:   m.updatedAt,
	}, nil
}

func (f *fakeModels) Detail(ctx context.Context, vis domain.VisibilityFilter, id domain.ModelID) (*domain.ModelDetail, error) {
	m := f.byID[id]
	if m == nil {
		return nil, domain.ErrNotFound
	}
	p := domain.Principal{UserID: vis.UserID, Role: vis.Role, Groups: vis.GroupIDs}
	if !m.visibleTo(p) {
		// 与适配器一致：不存在与不可见对外同形。
		return nil, domain.ErrNotFound
	}
	// Detail 只做 ACL（不看发布状态与来源状态）：真实适配器的 visibleClause 会把
	// 这两种状态折进可见性，这里有意保持更窄的判定，好让用例层的状态守卫可被覆盖。
	return &domain.ModelDetail{ModelSummary: m.summary(nil), SourceID: m.sourceID}, nil
}

func (f *fakeModels) Versions(ctx context.Context, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	target := f.byID[modelID]
	if target == nil {
		return nil, nil
	}
	p := domain.Principal{UserID: vis.UserID, Role: vis.Role, Groups: vis.GroupIDs}
	if !target.visibleTo(p) {
		// 目标版本不可见：不列它所在组的其它版本（不可见 = 不存在）。
		return nil, nil
	}
	members := f.groupMembers(modelID)
	sort.SliceStable(members, func(i, j int) bool {
		if members[i].versionSort != members[j].versionSort {
			return members[i].versionSort > members[j].versionSort
		}
		if !members[i].updatedAt.Equal(members[j].updatedAt) {
			return members[i].updatedAt.After(members[j].updatedAt)
		}
		return members[i].id < members[j].id
	})
	out := []domain.ModelVersion{}
	for _, m := range members {
		if !m.visibleTo(p) {
			continue
		}
		out = append(out, domain.ModelVersion{
			ModelID:      m.id,
			VersionLabel: m.versionLabel,
			VersionSort:  m.versionSort,
			State:        m.state,
			Notes:        m.notes,
			IsCurrent:    m.id == modelID,
		})
	}
	return out, nil
}

func (f *fakeModels) PatchMetadata(ctx context.Context, id domain.ModelID, expected int64, patch domain.MetadataPatch, now time.Time) (int64, error) {
	m := f.byID[id]
	if m == nil {
		return 0, domain.ErrNotFound
	}
	if m.rowVersion != expected {
		return 0, domain.ErrPreconditionFailed
	}
	if patch.DisplayName != nil {
		m.displayName = *patch.DisplayName
	}
	if patch.Notes != nil {
		m.notes = *patch.Notes
	}
	m.rowVersion++
	m.updatedAt = now
	return m.rowVersion, nil
}

func (f *fakeModels) UpdateSearchKey(ctx context.Context, id domain.ModelID, searchKey string) error {
	if f.byID[id] == nil {
		return domain.ErrNotFound
	}
	return nil
}

func (f *fakeModels) SearchVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (*domain.SearchResult, error) {
	f.mu.Lock()
	got := spec
	f.lastSpec = &got
	f.searchCalls++
	f.searchSpecs = append(f.searchSpecs, spec)
	hook, make_ := f.searchHook, f.searchMake
	f.mu.Unlock()
	if hook != nil {
		hook(spec)
	}
	var res *domain.SearchResult
	if make_ != nil {
		res = make_(spec)
	}
	if res == nil {
		res = &domain.SearchResult{}
	}
	// 复刻适配器的端口契约（设计稿 §10.5）：跳过就不要这些聚合，返回零值。
	// 假件必须照做，否则"命中时什么都不发"在用例层就永远测不出真假。
	if spec.SkipFacets {
		res.Facets = domain.Facets{}
	}
	if spec.SkipTotal {
		res.TotalEstimate = 0
	}
	return res, nil
}

func (f *fakeModels) BySource(ctx context.Context, sourceID domain.SourceID) (*domain.Model, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeModels) Create(ctx context.Context, m domain.Model) (bool, error) {
	return false, domain.ErrUnsupported
}

func (f *fakeModels) SuggestVisible(ctx context.Context, vis domain.VisibilityFilter, prefix string, types []domain.TagType, limit int) ([]domain.TagSuggestion, error) {
	return nil, domain.ErrUnsupported
}

func (f *fakeModels) SetState(ctx context.Context, id domain.ModelID, state domain.ModelState, published, candidate *domain.RevisionID, now time.Time) error {
	return domain.ErrUnsupported
}

func (f *fakeModels) ListPending(ctx context.Context, vis domain.VisibilityFilter, after *domain.CursorPosition, limit int) ([]domain.ReviewItem, error) {
	return nil, domain.ErrUnsupported
}

func (f *fakeModels) CountVisibleWithTag(ctx context.Context, vis domain.VisibilityFilter, tagID domain.TagID) (int, error) {
	return 0, domain.ErrUnsupported
}

func (f *fakeModels) TagsForModel(ctx context.Context, id domain.ModelID) ([]domain.Tag, error) {
	return nil, nil
}

func (f *fakeModels) AssignGroup(ctx context.Context, modelID domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error {
	return domain.ErrUnsupported
}

// ---------------------------------------------------------------------------
// 模型组
// ---------------------------------------------------------------------------

type fakeGroup struct {
	id        domain.ModelGroupID
	key       string
	title     string
	manual    bool
	createdAt time.Time
}

type fakeGroups struct {
	byID   map[domain.ModelGroupID]*fakeGroup
	byKey  map[string]domain.ModelGroupID
	models *fakeModels

	renames []domain.ModelGroupID
	assigns []fakeAssign
}

type fakeAssign struct {
	groupID  domain.ModelGroupID
	modelIDs []domain.ModelID
	locked   bool
}

func (f *fakeGroups) memberCount(id domain.ModelGroupID) int {
	n := 0
	for _, m := range f.models.byID {
		if m.groupID == id {
			n++
		}
	}
	return n
}

func (f *fakeGroups) view(g *fakeGroup) *domain.ModelGroup {
	return &domain.ModelGroup{
		ID:          g.id,
		GroupKey:    g.key,
		Title:       g.title,
		Manual:      g.manual,
		MemberCount: f.memberCount(g.id),
		CreatedAt:   g.createdAt,
	}
}

func (f *fakeGroups) Ensure(ctx context.Context, groupKey, title string, now time.Time) (*domain.ModelGroup, error) {
	if id, ok := f.byKey[groupKey]; ok {
		return f.view(f.byID[id]), nil
	}
	id := domain.ModelGroupID("mg_" + groupKey)
	g := &fakeGroup{id: id, key: groupKey, title: title, createdAt: now}
	f.byID[id] = g
	f.byKey[groupKey] = id
	return f.view(g), nil
}

func (f *fakeGroups) Get(ctx context.Context, id domain.ModelGroupID) (*domain.ModelGroup, error) {
	g := f.byID[id]
	if g == nil {
		return nil, domain.ErrNotFound
	}
	return f.view(g), nil
}

func (f *fakeGroups) List(ctx context.Context) ([]domain.ModelGroup, error) {
	out := []domain.ModelGroup{}
	for _, g := range f.byID {
		out = append(out, *f.view(g))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeGroups) Rename(ctx context.Context, id domain.ModelGroupID, title string, now time.Time) error {
	g := f.byID[id]
	if g == nil {
		return domain.ErrNotFound
	}
	g.title = title
	g.manual = true
	f.renames = append(f.renames, id)
	return nil
}

func (f *fakeGroups) AssignMembers(ctx context.Context, groupID domain.ModelGroupID, modelIDs []domain.ModelID, locked bool, now time.Time) error {
	f.assigns = append(f.assigns, fakeAssign{groupID: groupID, modelIDs: append([]domain.ModelID(nil), modelIDs...), locked: locked})
	for _, id := range modelIDs {
		m := f.models.byID[id]
		if m == nil {
			return domain.ErrNotFound
		}
		m.groupID = groupID
		m.groupLocked = locked
	}
	return nil
}

func (f *fakeGroups) Members(ctx context.Context, id domain.ModelGroupID) ([]domain.ModelSummary, error) {
	if f.byID[id] == nil {
		return nil, domain.ErrNotFound
	}
	var out []domain.ModelSummary
	for _, m := range f.models.byID {
		if m.groupID != id {
			continue
		}
		s := m.summary(nil)
		s.GroupKey = f.byID[id].key
		s.GroupTitle = f.byID[id].title
		s.VersionCount = f.memberCount(id)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].VersionSort != out[j].VersionSort {
			return out[i].VersionSort > out[j].VersionSort
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// 审计与代次
// ---------------------------------------------------------------------------

type fakeAudit struct{ events []domain.AuditEvent }

func (a *fakeAudit) Append(ctx context.Context, e domain.AuditEvent) error {
	a.events = append(a.events, e)
	return nil
}

func (a *fakeAudit) List(ctx context.Context, f domain.AuditFilter) ([]domain.AuditEvent, error) {
	return a.events, nil
}

// actions 返回已写入的审计动作名，便于断言"写了哪些事件"。
func (a *fakeAudit) actions() []string {
	out := make([]string, 0, len(a.events))
	for _, e := range a.events {
		out = append(out, e.Action)
	}
	return out
}

func (a *fakeAudit) find(action string) (domain.AuditEvent, bool) {
	for _, e := range a.events {
		if e.Action == action {
			return e, true
		}
	}
	return domain.AuditEvent{}, false
}

type fakeSettings struct {
	policyEpoch, catalogEpoch int64
}

func (s *fakeSettings) Epochs(ctx context.Context) (int64, int64, error) {
	return s.policyEpoch, s.catalogEpoch, nil
}

func (s *fakeSettings) BumpPolicy(ctx context.Context, now time.Time) error {
	s.policyEpoch++
	return nil
}

func (s *fakeSettings) BumpCatalog(ctx context.Context, now time.Time) error {
	s.catalogEpoch++
	return nil
}

// ---------------------------------------------------------------------------
// 授权与解析
// ---------------------------------------------------------------------------

type fakeAuthorizer struct {
	models *fakeModels
	// divergentEditable 让 Editable 与 p.IsEditor() **故意分叉**（返回二者的"反"）。
	//
	// 为什么需要这个开关：生产实现里 Editable 恰好是 `p.IsEditor() && Visible(...)`，
	// 两条口径永远一致，于是"app 的 403 用的是哪一条"根本测不出来——把 ensurePatchable
	// 改回 Authorizer.Editable，用例照样全绿。只有让两者分叉，谓词用例才能真正钉住实现。
	// 默认关闭：其它用例仍然要一个行为正常的授权假件。
	divergentEditable bool
}

func (a fakeAuthorizer) Resolve(ctx context.Context, tx Tx, p domain.Principal) (domain.VisibilityFilter, error) {
	pe, ce, err := tx.Settings().Epochs(ctx)
	if err != nil {
		return domain.VisibilityFilter{}, err
	}
	return domain.VisibilityFilter{
		UserID:       p.UserID,
		Role:         p.Role,
		GroupIDs:     p.Groups,
		PolicyEpoch:  pe,
		CatalogEpoch: ce,
	}, nil
}

func (a fakeAuthorizer) Visible(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error) {
	fm := a.models.byID[m.ID]
	if fm == nil {
		return false, nil
	}
	return fm.visibleTo(p), nil
}

func (a fakeAuthorizer) Editable(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error) {
	ok, err := a.Visible(ctx, tx, p, m)
	if a.divergentEditable {
		// 取反：可见的 viewer 被放行、可见的 editor 被拒绝——两个方向都与 IsEditor 相反，
		// 于是"实现走的是哪条谓词"在结果上无法掩盖（见 divergentEditable 的注释）。
		return !(ok && p.IsEditor()), err
	}
	return ok && p.IsEditor(), err
}

func (a fakeAuthorizer) VisibleForReview(ctx context.Context, tx Tx, p domain.Principal, m *domain.Model) (bool, error) {
	ok, err := a.Visible(ctx, tx, p, m)
	return ok && p.IsAdmin(), err
}

// fakePlanner 委托真实的 Parser/Codec（internal/search 不依赖本包，不会成环）。
//
// 为什么不用纯假件：游标的"绑定维度"（用户/筛选/代次/收敛模式哈希）是 codec 的真实行为，
// 假成"永远返回 nil"就只能测到 app 有没有调用 Validate，测不到"交叉使用会不会失效"。
// 这里只额外记录调用参数，供断言"解析产物唯一真相"。
type fakePlanner struct {
	parser *search.Parser
	codec  *search.Codec

	lastRaw   string
	lastLimit int
	lastOpts  []domain.SearchOption
}

func newFakePlanner() *fakePlanner {
	return &fakePlanner{parser: search.NewParser(), codec: search.NewCodec()}
}

func (p *fakePlanner) Parse(raw string, f domain.Filters, limit int, opts ...domain.SearchOption) (domain.SearchSpec, error) {
	p.lastRaw = raw
	p.lastLimit = limit
	p.lastOpts = opts
	return p.parser.Parse(raw, f, limit, opts...)
}

func (p *fakePlanner) Encode(pos domain.CursorPosition) string { return p.codec.Encode(pos) }
func (p *fakePlanner) Decode(s string) (domain.CursorPosition, error) {
	return p.codec.Decode(s)
}
func (p *fakePlanner) Validate(pos domain.CursorPosition, hash string, pr domain.Principal, pe, ce int64) error {
	return p.codec.Validate(pos, hash, pr, pe, ce)
}
func (p *fakePlanner) FilterHash(f domain.Filters, rawQuery string) string {
	return search.FilterHash(f, rawQuery)
}

// ---------------------------------------------------------------------------
// 组装
// ---------------------------------------------------------------------------

// fakeAuth / fakeHasher 只为满足 New() 的必需依赖校验；本包用例不涉及登录。
type fakeAuth struct{}

func (fakeAuth) Authenticate(ctx context.Context, username, password string) (*LoginResult, error) {
	return nil, domain.ErrUnsupported
}
func (fakeAuth) Principal(ctx context.Context, token string) (*domain.Principal, error) {
	return nil, domain.ErrUnauthorized
}
func (fakeAuth) Logout(ctx context.Context, token string) error { return nil }

type fakeHasher struct{}

func (fakeHasher) Hash(password string) (string, error)       { return "hash", nil }
func (fakeHasher) Verify(hash, password string) (bool, error) { return false, nil }

// fixedNow 是测试固定时钟：审计时间与 created_at 必须可预期。
var fixedNow = time.Date(2026, 11, 21, 6, 0, 0, 0, time.UTC)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return fixedNow }

// fakeCatalog 复刻 catalog.Patch 的两件事：授权判定（编辑者及以上）与把补丁写进模型，
// 其余用例不在本包测试范围内。写库走 tx.Models().PatchMetadata，
// 这样 notes 的三态语义（nil 不改 / 空串清空）能在这里被端到端观察到。
type fakeCatalog struct {
	patches []domain.MetadataPatch
}

func (c *fakeCatalog) Patch(ctx context.Context, tx Tx, p domain.Principal, id domain.ModelID, expected int64, patch domain.MetadataPatch) (*domain.Model, error) {
	c.patches = append(c.patches, patch)
	if !p.IsEditor() {
		return nil, domain.ErrForbidden
	}
	if _, err := tx.Models().Get(ctx, id); err != nil {
		return nil, domain.ErrNotFound
	}
	if _, err := tx.Models().PatchMetadata(ctx, id, expected, patch, fixedNow); err != nil {
		return nil, err
	}
	return &domain.Model{ID: id}, nil
}

func (c *fakeCatalog) Review(ctx context.Context, tx Tx, p domain.Principal, rev domain.RevisionID, expected int64, dec ReviewDecision) error {
	return domain.ErrUnsupported
}

func (c *fakeCatalog) BulkTag(ctx context.Context, tx Tx, p domain.Principal, req BulkTagRequest) (*BulkTagResult, error) {
	return nil, domain.ErrUnsupported
}

// testApp 组装一套带假件的 App，并返回各假件供断言。
type testApp struct {
	*App
	store      *fakeStore
	models     *fakeModels
	groups     *fakeGroups
	sources    *fakeSources
	roots      *fakeRoots
	audit      *fakeAudit
	settings   *fakeSettings
	authorizer fakeAuthorizer
	planner    *fakePlanner
	catalog    *fakeCatalog
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	return newTestAppWith(t, func(*fakeAuthorizer) {})
}

// newTestAppWith 在装配前给授权假件留一个调整点（目前只有"故意分叉 Editable"用得上）。
func newTestAppWith(t *testing.T, tweakAuthorizer func(*fakeAuthorizer)) *testApp {
	t.Helper()
	return newTestAppDeps(t, fixedClock{}, Config{}, tweakAuthorizer)
}

// newTestAppDeps 是可注入时钟与配置的装配入口（分面/总数缓存的 TTL 与开关用例要用：
// 真的 sleep 30 s 不现实，关掉缓存也要能显式配）。
func newTestAppDeps(t *testing.T, clock Clock, cfg Config, tweakAuthorizer func(*fakeAuthorizer)) *testApp {
	t.Helper()
	store := newFakeStore()
	authorizer := fakeAuthorizer{models: store.tx.models}
	tweakAuthorizer(&authorizer)
	planner := newFakePlanner()
	catalog := &fakeCatalog{}
	application, err := New(Deps{
		Store:      store,
		Clock:      clock,
		IDs:        RandomIDGen{},
		Auth:       fakeAuth{},
		Authorizer: authorizer,
		Catalog:    catalog,
		Planner:    planner,
		Hasher:     fakeHasher{},
		Config:     cfg,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &testApp{
		App:        application,
		store:      store,
		models:     store.tx.models,
		groups:     store.tx.groups,
		sources:    store.tx.sources,
		roots:      store.tx.roots,
		audit:      store.tx.audit,
		settings:   store.tx.settings,
		authorizer: authorizer,
		planner:    planner,
		catalog:    catalog,
	}
}

// 主体构造。角色用 domain 常量，避免测试里出现魔法字符串。
var (
	userRegular = domain.Principal{UserID: "usr-regular", Username: "regular", Role: domain.RoleViewer, Active: true}
	userEditor  = domain.Principal{UserID: "usr-editor", Username: "editor", Role: domain.RoleEditor, Active: true}
	userAdmin   = domain.Principal{UserID: "usr-admin", Username: "admin", Role: domain.RoleAdmin, Active: true}
)

// versionSort 复刻适配器的版本排序键（major*1e12 + minor*1e6 + patch）。
func versionSort(major, minor, patch int64) int64 {
	return major*1_000_000_000_000 + minor*1_000_000 + patch
}

// ---------------------------------------------------------------------------
// 来源与根目录（下载用例 app/download.go 用；其余用例不触及这两个仓储）
// ---------------------------------------------------------------------------

// fakeSources 复刻 SourceRepo 的读语义：只实现下载用例真正调用的 Get，
// 其余方法返回 errFakeNotImplemented——「用例偷偷多用了端口」会立刻显形，
// 而不是被一个永远返回零值的桩掩盖。
type fakeSources struct {
	byID map[domain.SourceID]*domain.Source
}

func newFakeSources() *fakeSources {
	return &fakeSources{byID: map[domain.SourceID]*domain.Source{}}
}

func (s *fakeSources) add(src domain.Source) { s.byID[src.ID] = &src }

func (s *fakeSources) Get(ctx context.Context, id domain.SourceID) (*domain.Source, error) {
	if src, ok := s.byID[id]; ok {
		return src, nil
	}
	return nil, domain.ErrNotFound
}

func (s *fakeSources) ByPath(ctx context.Context, rootID domain.RootID, relPath string) (*domain.Source, error) {
	return nil, errFakeNotImplemented
}
func (s *fakeSources) ListByRoot(ctx context.Context, rootID domain.RootID) ([]domain.Source, error) {
	return nil, errFakeNotImplemented
}
func (s *fakeSources) Upsert(ctx context.Context, src domain.Source) (*domain.Source, error) {
	return nil, errFakeNotImplemented
}
func (s *fakeSources) MarkMissingNotSeen(ctx context.Context, rootID domain.RootID, scanGeneration int64, now time.Time) (int64, error) {
	return 0, errFakeNotImplemented
}
func (s *fakeSources) SetStatus(ctx context.Context, id domain.SourceID, status domain.SourceStatus, now time.Time) error {
	return errFakeNotImplemented
}
func (s *fakeSources) Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error {
	return errFakeNotImplemented
}

// fakeRoots 与 fakeSources 同形：只实现 RootRepo.Get。
type fakeRoots struct {
	byID map[domain.RootID]*domain.Root
}

func newFakeRoots() *fakeRoots {
	return &fakeRoots{byID: map[domain.RootID]*domain.Root{}}
}

func (r *fakeRoots) add(root domain.Root) { r.byID[root.ID] = &root }

func (r *fakeRoots) Get(ctx context.Context, id domain.RootID) (*domain.Root, error) {
	if root, ok := r.byID[id]; ok {
		return root, nil
	}
	return nil, domain.ErrNotFound
}

func (r *fakeRoots) Create(ctx context.Context, root domain.Root) error { return errFakeNotImplemented }
func (r *fakeRoots) List(ctx context.Context) ([]domain.Root, error) {
	return nil, errFakeNotImplemented
}
func (r *fakeRoots) SetEnabled(ctx context.Context, id domain.RootID, enabled bool) error {
	return errFakeNotImplemented
}
func (r *fakeRoots) SetTrusted(ctx context.Context, id domain.RootID, trusted bool) error {
	return errFakeNotImplemented
}
func (r *fakeRoots) SetFilenameTags(ctx context.Context, id domain.RootID, enabled bool) error {
	return errFakeNotImplemented
}
func (r *fakeRoots) SetDownloadEnabled(ctx context.Context, id domain.RootID, enabled bool) error {
	return errFakeNotImplemented
}
