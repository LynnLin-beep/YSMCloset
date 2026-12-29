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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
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
	// tags 是该版本挂的标签（设计稿 §13 单遍分面聚合的唯一数据源）。
	//
	// 顺序无关：分面按 (count DESC, name ASC) 重新排序。同一标签在一个版本里只出现
	// 一次——model_tags 的主键就是这么定义的，假件不模拟"同一标签挂两次"这种违约数据。
	tags []domain.Tag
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
	// lastReadSpec 是**最后一次进入模型仓储读路径**（SearchVisible / ListRepresentativeIDs /
	// FacetsVisible）看到的 spec。
	//
	// 为什么不能只看 SearchVisible：代表 id 快照的未命中路径（设计稿 §11）已经不再调它了，
	// 而"收敛开关/游标必须由 planner 写进解析产物再交给持久层"这条断言仍然要能观察。
	lastRead *domain.SearchSpec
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

	// ---- 代表 id 快照（设计稿 §11）----
	//
	// computeSearch 为真时 SearchVisible **按 byID 真算**（收敛、游标、VersionCount 全都有），
	// 供"命中路径与回源路径逐字段相等"这类用例使用；为假时仍走 searchMake 桩
	// （既有用例只关心"回源几次、带没带跳过标志"）。
	computeSearch bool
	// repCalls / byIDsCalls / facetsCalls 数快照构建、回表与"只算分面"的次数：
	// 未命中路径 = 建一次快照 + 算一次分面 + 回表出页；命中路径 = 只回表。
	repCalls    int
	byIDsCalls  int
	facetsCalls int
	// repHook 在 ListRepresentativeIDs 真正开算之前调用（并发单飞用例要卡住领头者）。
	repHook func()
	// facetsHook / facetsErr 供 §12 的 SWR 用例用：hook 在 FacetsVisible 返回**之前**调用
	// （把后台刷新卡在中间，好让"刷新期间到来的请求"有窗口可测）；err 让分面查询直接失败
	// （后台刷新失败路径——响应必须照旧返回旧快照）。
	//
	// §13 之后"分面是谁算的"有两种可能（单遍 / FacetsVisible），所以另有
	// facetCountsHook/facetCountsErr：SWR 用例要求"整次重建失败"，两条路径都得能被注入，
	// 否则只注入一侧会命中另一侧的退路。
	facetsHook func()
	facetsErr  error
	// facetCountsCalls 数 FacetCountsForModels（单遍路径的**每批**聚合查询）被调用的次数。
	//
	// 它与 facetsCalls 的比例是"这次重建走了哪条路径"的直接证据：无分面筛选 → 单遍
	// （facetCounts >= 1、facets 不变）；有筛选或单遍失败退路 → facets +1。
	facetCountsCalls int
	facetCountsHook  func()
	facetCountsErr   error
	// countsWholeGroup 是 §13 等价用例的**变异开关**：为真时 FacetCountsForModels 按
	// **整组所有版本**计数（而不是只数传入的代表版本）。这就等于"按标签出现次数计数、
	// 不去重到版本"——分面必须只数代表版本，于是等价用例必须因此变红
	// （见 TestFacetsOnePassMutationCountsEveryVersion）。
	countsWholeGroup bool
	// hiddenByID 让 ByIDs 对这些 id "取不回"：模拟快照建好后行被删/不可见，
	// 用来单独钉住"行数不匹配 ⇒ 快照失效"这条路径（不必真的改数据）。
	hiddenByID map[domain.ModelID]bool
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

// recordReadSpec 记录"最后一次进入模型仓储读路径"的 spec（调用方必须持有 mu）。
func (f *fakeModels) recordReadSpec(spec domain.SearchSpec) {
	got := spec
	f.lastRead = &got
}

// readSpec 返回最后一次进入读路径的 spec（含 SearchVisible / ListRepresentativeIDs / FacetsVisible）。
func (f *fakeModels) readSpec() (domain.SearchSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastRead == nil {
		return domain.SearchSpec{}, false
	}
	return *f.lastRead, true
}

// setComputeSearch 让 SearchVisible 按登记的行**真算**结果（见字段注释）。
func (f *fakeModels) setComputeSearch() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.computeSearch = true
}

// setReplaceHook 让 ByIDs 对某些 id "取不回"（模拟快照建好后行被删或刚被挡掉）。
func (f *fakeModels) setHiddenIDs(ids ...domain.ModelID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hiddenByID == nil {
		f.hiddenByID = map[domain.ModelID]bool{}
	}
	for _, id := range ids {
		f.hiddenByID[id] = true
	}
}

// repCallCount / byIDsCallCount 返回快照构建与回表的次数。
func (f *fakeModels) repCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.repCalls
}

func (f *fakeModels) byIDsCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byIDsCalls
}

// setRepHook 设置"进入 ListRepresentativeIDs 时"的回调（不持锁调用）。
func (f *fakeModels) setRepHook(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.repHook = fn
}

// setFacetsHook 设置"FacetsVisible 返回之前"的回调（不持锁调用）。
func (f *fakeModels) setFacetsHook(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.facetsHook = fn
}

// setFacetsErr 让 FacetsVisible 以给定错误失败（nil 恢复正常行为）。
func (f *fakeModels) setFacetsErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.facetsErr = err
}

// setFacetBuildHook 让"重建分面"在**两条路径**上都卡住：单遍的 TagsForModels 与
// 退路的 FacetsVisible 各挂同一个回调（谁先到谁先卡）。
//
// 为什么 SWR 用例要用这个而不是 setFacetsHook：§13 之后无筛选重建先走单遍，
// 只卡 FacetsVisible 等于"卡住一条根本不会执行的分支"，用例会在超时上红，
// 而不是在它想钉的语义上红。
func (f *fakeModels) setFacetBuildHook(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.facetsHook, f.facetCountsHook = fn, fn
}

// setFacetBuildErr 让"重建分面"整体失败：两条路径都注入同一个错误（理由同上）。
func (f *fakeModels) setFacetBuildErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.facetsErr, f.facetCountsErr = err, err
}

// setFacetCountsErr 让 FacetCountsForModels 以给定错误失败（nil 恢复正常行为）：钉住 §13 的
// 退路"单遍出错 → 退回 FacetsVisible，结果不变"。
func (f *fakeModels) setFacetCountsErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.facetCountsErr = err
}

// setCountsWholeGroup 打开 §13 等价用例的变异开关（见 countsWholeGroup 字段注释）。
func (f *fakeModels) setCountsWholeGroup(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.countsWholeGroup = on
}

// facetCountsCallCount 返回 FacetCountsForModels（单遍聚合，按批）被调用的次数。
func (f *fakeModels) facetCountsCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.facetCountsCalls
}

// matchesKeywords 复刻适配器关键词谓词的**可用子集**（§13 等价用例需要"关键词真的
// 能缩小可见集"，否则关键词那一行测的其实还是无筛选）。
//
// 生产谓词是 AND 语义：所有前缀词元都要命中（FTS5 前缀）且所有 CJK 字面都要包含
// （search_key/display_name 的 LIKE）。这里按 display_name 的 casefold 归一键做
// "前缀词 = 子串（前缀更严，子串更宽，但用例只用一个词，不区分）+ CJK 字面包含"，
// 不复刻 FTS5 的分词与排序——那部分的权威在适配器层用例里。
func (m *fakeModel) matchesKeywords(spec domain.SearchSpec) bool {
	key := strings.ToLower(m.displayName)
	for _, term := range spec.PrefixTerms {
		term = strings.ToLower(strings.TrimSpace(term))
		if term != "" && !strings.Contains(key, term) {
			return false
		}
	}
	for _, lit := range spec.CJKLiterals {
		lit = strings.TrimSpace(lit)
		if lit != "" && !strings.Contains(key, lit) {
			return false
		}
	}
	return true
}

// principalOf 用可见集反构主体（假件的可见性判定与生产 visibleClause 同源：只看组）。
func principalOf(vis domain.VisibilityFilter) domain.Principal {
	return domain.Principal{UserID: vis.UserID, Role: vis.Role, Groups: vis.GroupIDs}
}

// snapshotRow 是假件眼里的一行代表版本：id + 排序键 + 可见版本数。
type snapshotRow struct {
	id     domain.ModelID
	micros int64
	count  int32
}

// groupKeyOf 复刻"有组按组、无组自成一组"（ADR 0003 §3）：
// 未分组模型不能因为 groupID 都是空串就被合成一个组。
func groupKeyOf(m *fakeModel) string {
	if m.groupID != "" {
		return string(m.groupID)
	}
	return "model:" + string(m.id)
}

// betterRep 复刻 ADR 0003 §3 的代表版本规则：
// version_sort 大者优先，同值 updated_at 新者优先，再同值 id 小者优先。
func betterRep(a, b *fakeModel) bool {
	if a.versionSort != b.versionSort {
		return a.versionSort > b.versionSort
	}
	if !a.updatedAt.Equal(b.updatedAt) {
		return a.updatedAt.After(b.updatedAt)
	}
	return a.id < b.id
}

// snapshotRows 复刻适配器 ListRepresentativeIDs 的语义：
// 可见性先于收敛、代表版本规则同上、排序 (updated_at DESC, id ASC)。
func (f *fakeModels) snapshotRows(vis domain.VisibilityFilter, spec domain.SearchSpec) []snapshotRow {
	p := principalOf(vis)
	visible := make([]*fakeModel, 0, len(f.byID))
	for _, m := range f.byID {
		if m.visibleTo(p) && m.matchesKeywords(spec) {
			visible = append(visible, m)
		}
	}
	// 先按 id 排序：map 迭代无序，不排的话"同 updated_at 同版本号"的行在两份快照里
	// 可能互换，测试会随机红。
	sort.Slice(visible, func(i, j int) bool { return visible[i].id < visible[j].id })

	var out []snapshotRow
	if spec.Ungrouped {
		for _, m := range visible {
			out = append(out, snapshotRow{id: m.id, micros: m.updatedAt.UTC().UnixMicro(), count: 1})
		}
	} else {
		counts := map[string]int32{}
		reps := map[string]*fakeModel{}
		for _, m := range visible {
			key := groupKeyOf(m)
			counts[key]++
			if rep := reps[key]; rep == nil || betterRep(m, rep) {
				reps[key] = m
			}
		}
		for key, rep := range reps {
			out = append(out, snapshotRow{id: rep.id, micros: rep.updatedAt.UTC().UnixMicro(), count: counts[key]})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].micros != out[j].micros {
			return out[i].micros > out[j].micros
		}
		return out[i].id < out[j].id
	})
	return out
}

// computeSearchVisible 是"回源路径"的内存实现：分页键与适配器逐条一致
// （游标是 (updated_at DESC, id ASC) 上的开区间），Limit+1 条供调用方判页。
func (f *fakeModels) computeSearchVisible(vis domain.VisibilityFilter, spec domain.SearchSpec) *domain.SearchResult {
	rows := f.snapshotRows(vis, spec)
	start := 0
	if after := spec.After; after != nil {
		for start < len(rows) {
			r := rows[start]
			if r.micros < after.UpdatedAtMicro ||
				(r.micros == after.UpdatedAtMicro && r.id > after.ModelID) {
				break
			}
			start++
		}
	}
	limit := spec.Limit
	if limit <= 0 {
		limit = 1
	}
	end := start + limit + 1
	if end > len(rows) {
		end = len(rows)
	}
	items := make([]domain.ModelSummary, 0, end-start)
	for _, r := range rows[start:end] {
		if m := f.byID[r.id]; m != nil {
			summary := m.summary(nil)
			summary.VersionCount = int(r.count)
			items = append(items, summary)
		}
	}
	// 分面与 FacetsVisible 返回**同一份**（同一段 facetsForVisible）：未命中路径现在从
	// FacetsVisible 取分面、关缓存实例从整查取分面，两边必须可比，否则等价性用例测的
	// 就不是同一件事。
	return &domain.SearchResult{Items: items, TotalEstimate: len(rows), Facets: f.facetsForVisible(vis, spec)}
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
	f.recordReadSpec(spec)
	f.searchCalls++
	f.searchSpecs = append(f.searchSpecs, spec)
	hook, make_, compute := f.searchHook, f.searchMake, f.computeSearch
	f.mu.Unlock()
	if hook != nil {
		hook(spec)
	}
	var res *domain.SearchResult
	switch {
	case compute:
		res = f.computeSearchVisible(vis, spec)
	case make_ != nil:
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

// ListRepresentativeIDs 复刻适配器契约（设计稿 §11.2）：整份有序代表 id 列表，
// 忽略 spec.After，limit>0 是硬上限。VersionCount 只数**可见**版本。
func (f *fakeModels) ListRepresentativeIDs(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec, limit int) ([]domain.ModelID, []int32, []int64, error) {
	f.mu.Lock()
	f.repCalls++
	f.recordReadSpec(spec)
	hook := f.repHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	rows := f.snapshotRows(vis, spec)
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	ids := make([]domain.ModelID, len(rows))
	counts := make([]int32, len(rows))
	micros := make([]int64, len(rows))
	for i, r := range rows {
		ids[i], counts[i], micros[i] = r.id, r.count, r.micros
	}
	return ids, counts, micros, nil
}

// facetsCallCount 返回"只算分面"这条端口被调用的次数。
func (f *fakeModels) facetsCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.facetsCalls
}

// facetsForVisible 是假件对**适配器分面 SQL** 的独立复刻（设计稿 §13 的对照口径）：
//
//	SELECT t.id, t.type, t.name, COUNT(*)
//	  FROM model_tags mt JOIN <可见代表集> v ON v.id = mt.model_id
//	  JOIN tags t ON t.id = mt.tag_id
//	 GROUP BY t.id ORDER BY c DESC, t.name ASC   （每类型最多 domain.FacetLimit 条）
//
// 刻意**不复用** app.FacetsFromTags：§13 的等价用例要比的是"两份独立实现"——
// 一份在这个假件里（代表 SQL 的聚合口径），一份在用例层的单遍重建里。共用一份实现
// 会让两边同时错、同时绿，等价断言就退化成"函数等于它自己"。
//
// 与 SQL 的唯一差异是并列时的次序：SQL 的 `ORDER BY c DESC, name ASC` 对 (c, name)
// 相同的行不定义顺序，实现里按 TagID 补足确定性（否则 map 迭代序会让用例随机红）。
// 用例数据避免在截断边界上出现 (c, name) 并列。
func (f *fakeModels) facetsForVisible(vis domain.VisibilityFilter, spec domain.SearchSpec) domain.Facets {
	type acc struct {
		name  string
		typ   domain.TagType
		count int
	}
	counts := map[domain.TagID]*acc{}
	for _, row := range f.snapshotRows(vis, spec) {
		m := f.byID[row.id]
		if m == nil {
			continue
		}
		for _, tag := range m.tags {
			a := counts[tag.ID]
			if a == nil {
				a = &acc{name: tag.Name, typ: tag.Type}
				counts[tag.ID] = a
			}
			a.count++
		}
	}
	out := domain.Facets{
		Author:    []domain.FacetCount{},
		Work:      []domain.FacetCount{},
		Character: []domain.FacetCount{},
		Rating:    []domain.FacetCount{},
		Custom:    []domain.FacetCount{},
	}
	for id, a := range counts {
		c := domain.FacetCount{TagID: id, Type: a.typ, Name: a.name, Count: a.count}
		switch a.typ {
		case domain.TagAuthor:
			out.Author = append(out.Author, c)
		case domain.TagWork:
			out.Work = append(out.Work, c)
		case domain.TagCharacter:
			out.Character = append(out.Character, c)
		case domain.TagRating:
			out.Rating = append(out.Rating, c)
		case domain.TagCustom:
			out.Custom = append(out.Custom, c)
		}
	}
	for _, list := range []*[]domain.FacetCount{&out.Author, &out.Work, &out.Character, &out.Rating, &out.Custom} {
		sort.Slice(*list, func(i, j int) bool {
			a, b := (*list)[i], (*list)[j]
			if a.Count != b.Count {
				return a.Count > b.Count
			}
			if a.Name != b.Name {
				return a.Name < b.Name
			}
			return a.TagID < b.TagID
		})
		if len(*list) > domain.FacetLimit {
			*list = (*list)[:domain.FacetLimit]
		}
	}
	return out
}

// FacetsVisible 复刻适配器契约（设计稿 §11.2 的未命中路径）：只算分面，不取列表、不数总数。
//
// 分面按上方的 facetsForVisible 真算（而不是返回一个与数据无关的常量）：§13 的等价性
// 用例要求"单遍聚合 == 这条路径的分面"，常量会让断言失去意义；同时它也让
// computeSearchVisible 与 FacetsVisible 天然返回同一份（两条都是"回源口径"）。
func (f *fakeModels) FacetsVisible(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) (domain.Facets, error) {
	f.mu.Lock()
	f.facetsCalls++
	f.recordReadSpec(spec)
	hook, failure := f.facetsHook, f.facetsErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if failure != nil {
		// 失败也要先记一次调用：SWR 用例要能区分"没去刷新"与"刷新了但失败"。
		return domain.Facets{}, failure
	}
	return f.facetsForVisible(vis, spec), nil
}

// FacetCountsForModels 复刻适配器契约（设计稿 §13.2 第 2 步）：返回**这一批** id 的
// 标签计数（(tag_id,type,name) → 该批里挂着它的 id 数）。
//
// 只数**传入 id 自己的**标签（不是整组）：分面数的是代表版本。变异开关 countsWholeGroup
// 会故意改成整组，用来证明等价用例真的有牙（见字段注释）。
// 不做截断、不做可见性过滤：与端口契约一致（合并/截断在 app.MergeFacetCounts 里）。
func (f *fakeModels) FacetCountsForModels(ctx context.Context, ids []domain.ModelID) ([]domain.FacetCount, error) {
	f.mu.Lock()
	f.facetCountsCalls++
	hook, failure, whole := f.facetCountsHook, f.facetCountsErr, f.countsWholeGroup
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if failure != nil {
		return nil, failure
	}
	byTag := make(map[domain.TagID]*domain.FacetCount, 64)
	inc := func(tag domain.Tag) {
		if c, ok := byTag[tag.ID]; ok {
			c.Count++
			return
		}
		byTag[tag.ID] = &domain.FacetCount{TagID: tag.ID, Type: tag.Type, Name: tag.Name, Count: 1}
	}
	for _, id := range ids {
		m := f.byID[id]
		if m == nil {
			continue
		}
		if whole {
			// 变异：把一个代表的标签"放大"成整组所有版本的标签（含重复标签 = 出现次数）。
			for _, member := range f.groupMembers(id) {
				for _, tag := range member.tags {
					inc(tag)
				}
			}
			continue
		}
		for _, tag := range m.tags {
			inc(tag)
		}
	}
	out := make([]domain.FacetCount, 0, len(byTag))
	for _, c := range byTag {
		out = append(out, *c)
	}
	return out, nil
}

// ByIDs 复刻适配器契约（设计稿 §11.2 第 3 步）：只回**当前可见**的行，
// 不可见/不存在/被 setHiddenIDs 标记的 id 直接缺席。
//
// 顺序刻意**倒着**返回：端口只承诺"取回这些行"，顺序由调用方按快照重排。
// 假件按入参顺序返回的话，"按快照顺序重排"那段代码在用例里就永远不会被检验。
func (f *fakeModels) ByIDs(ctx context.Context, vis domain.VisibilityFilter, ids []domain.ModelID) ([]domain.ModelSummary, error) {
	f.mu.Lock()
	f.byIDsCalls++
	hidden := make(map[domain.ModelID]bool, len(f.hiddenByID))
	for id, v := range f.hiddenByID {
		hidden[id] = v
	}
	f.mu.Unlock()

	p := principalOf(vis)
	out := make([]domain.ModelSummary, 0, len(ids))
	for i := len(ids) - 1; i >= 0; i-- {
		id := ids[i]
		m := f.byID[id]
		if m == nil || hidden[id] || !m.visibleTo(p) {
			continue
		}
		// VersionCount 留 0（组口径由快照 counts 覆盖），与适配器契约一致。
		out = append(out, m.summary(nil))
	}
	return out, nil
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
