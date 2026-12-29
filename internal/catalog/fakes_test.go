package catalog_test

import (
	"context"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/catalog"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// testNow 是注入时钟的固定时刻：测试不得读真实时间。
var testNow = time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

type fakeClock struct{ now time.Time }

func (c fakeClock) Now() time.Time { return c.now }

// ---- 仓储 stub ----------------------------------------------------------
//
// 每个 stub 内嵌 app.<Repo> 接口：只实现本 shard 用到的子集，
// 未实现的调用会因 nil 接口解引用而 panic，从而暴露越界依赖。
// stub 不启动事务，也不回滚——catalog 依赖「先全量校验、后写入」来保证整批原子。

type patchCall struct {
	ID       domain.ModelID
	Expected int64
	Patch    domain.MetadataPatch
	Now      time.Time
}

type setStateCall struct {
	ID        domain.ModelID
	State     domain.ModelState
	Published *domain.RevisionID
	Candidate *domain.RevisionID
	Now       time.Time
}

type modelRepo struct {
	app.ModelRepo

	models     map[domain.ModelID]*domain.Model
	tags       map[domain.ModelID][]domain.Tag
	patchCalls []patchCall
	setStates  []setStateCall
	searchKeys map[domain.ModelID]string

	getErr       error
	patchErr     error
	tagsErr      error
	setStateErr  error
	searchKeyErr error
}

func (r *modelRepo) Get(_ context.Context, id domain.ModelID) (*domain.Model, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	m, ok := r.models[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *m
	return &cp, nil
}

func (r *modelRepo) TagsForModel(_ context.Context, id domain.ModelID) ([]domain.Tag, error) {
	if r.tagsErr != nil {
		return nil, r.tagsErr
	}
	if _, ok := r.models[id]; !ok {
		return nil, domain.ErrNotFound
	}
	return append([]domain.Tag(nil), r.tags[id]...), nil
}

func (r *modelRepo) PatchMetadata(_ context.Context, id domain.ModelID, expected int64, patch domain.MetadataPatch, now time.Time) (int64, error) {
	r.patchCalls = append(r.patchCalls, patchCall{ID: id, Expected: expected, Patch: patch, Now: now})
	if r.patchErr != nil {
		return 0, r.patchErr
	}
	m, ok := r.models[id]
	if !ok {
		return 0, domain.ErrNotFound
	}
	if m.RowVersion != expected {
		return 0, domain.ErrPreconditionFailed
	}
	if patch.DisplayName != nil {
		m.DisplayName = *patch.DisplayName
	}
	for _, add := range patch.AddTags {
		r.addTag(id, add)
	}
	for _, rem := range patch.RemoveTags {
		r.removeTag(id, rem)
	}
	m.RowVersion++
	m.UpdatedAt = now
	return m.RowVersion, nil
}

func (r *modelRepo) UpdateSearchKey(_ context.Context, id domain.ModelID, searchKey string) error {
	if r.searchKeyErr != nil {
		return r.searchKeyErr
	}
	r.searchKeys[id] = searchKey
	return nil
}

func (r *modelRepo) SetState(_ context.Context, id domain.ModelID, state domain.ModelState, published, candidate *domain.RevisionID, now time.Time) error {
	r.setStates = append(r.setStates, setStateCall{ID: id, State: state, Published: published, Candidate: candidate, Now: now})
	if r.setStateErr != nil {
		return r.setStateErr
	}
	m, ok := r.models[id]
	if !ok {
		return domain.ErrNotFound
	}
	m.State = state
	m.PublishedRevisionID = derefRev(published)
	m.CandidateRevisionID = derefRev(candidate)
	m.UpdatedAt = now
	return nil
}

func (r *modelRepo) addTag(id domain.ModelID, tagID domain.TagID) {
	for _, t := range r.tags[id] {
		if t.ID == tagID {
			return
		}
	}
	r.tags[id] = append(r.tags[id], domain.Tag{ID: tagID})
}

func (r *modelRepo) removeTag(id domain.ModelID, tagID domain.TagID) {
	kept := r.tags[id][:0]
	for _, t := range r.tags[id] {
		if t.ID != tagID {
			kept = append(kept, t)
		}
	}
	r.tags[id] = kept
}

func derefRev(id *domain.RevisionID) domain.RevisionID {
	if id == nil {
		return ""
	}
	return *id
}

type publishCall struct {
	ID          domain.RevisionID
	ExpectedGen int64
	Now         time.Time
}

type revisionRepo struct {
	app.RevisionRepo

	revisions    map[domain.RevisionID]*domain.ModelRevision
	publishCalls []publishCall
	publishErr   error
	getErr       error
}

func (r *revisionRepo) Get(_ context.Context, id domain.RevisionID) (*domain.ModelRevision, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	rev, ok := r.revisions[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *rev
	return &cp, nil
}

func (r *revisionRepo) Publish(_ context.Context, id domain.RevisionID, expectedGen int64, now time.Time) error {
	r.publishCalls = append(r.publishCalls, publishCall{ID: id, ExpectedGen: expectedGen, Now: now})
	if r.publishErr != nil {
		return r.publishErr
	}
	rev, ok := r.revisions[id]
	if !ok {
		return domain.ErrNotFound
	}
	if rev.Generation != expectedGen {
		return domain.ErrPreconditionFailed
	}
	rev.PublishedAt = &now
	return nil
}

type tagRepo struct {
	app.TagRepo
	tags   map[domain.TagID]domain.Tag
	getErr error
}

func (r *tagRepo) Get(_ context.Context, id domain.TagID) (*domain.Tag, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	t, ok := r.tags[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := t
	return &cp, nil
}

type policyRepo struct {
	app.PolicyRepo
	policies  map[domain.TagID]domain.TagPolicy
	allErr    error
	forTagErr error
}

func (r *policyRepo) All(context.Context) ([]domain.TagPolicy, error) {
	if r.allErr != nil {
		return nil, r.allErr
	}
	out := make([]domain.TagPolicy, 0, len(r.policies))
	for _, p := range r.policies {
		out = append(out, p)
	}
	return out, nil
}

func (r *policyRepo) ForTag(_ context.Context, id domain.TagID) (*domain.TagPolicy, error) {
	if r.forTagErr != nil {
		return nil, r.forTagErr
	}
	p, ok := r.policies[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := p
	return &cp, nil
}

type sourceRepo struct {
	app.SourceRepo
	sources map[domain.SourceID]domain.Source
	getErr  error
}

func (r *sourceRepo) Get(_ context.Context, id domain.SourceID) (*domain.Source, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	s, ok := r.sources[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := s
	return &cp, nil
}

type settingsRepo struct {
	app.SettingsRepo
	policyEpoch  int64
	catalogEpoch int64
	policyBumps  int
	catalogBumps int
	bumpErr      error
}

func (r *settingsRepo) Epochs(context.Context) (int64, int64, error) {
	return r.policyEpoch, r.catalogEpoch, nil
}

func (r *settingsRepo) BumpPolicy(context.Context, time.Time) error {
	r.policyBumps++
	r.policyEpoch++
	return nil
}

func (r *settingsRepo) BumpCatalog(context.Context, time.Time) error {
	r.catalogBumps++
	r.catalogEpoch++
	return r.bumpErr
}

// fakeTx 实现 app.Tx；外部仓储不实现（未注入即 panic）。
// settings 刻意声明为接口类型：nil 时 tx.Settings() 返回未定型 nil，
// 用于覆盖「仓储未提供」分支。
type fakeTx struct {
	app.Tx

	models    *modelRepo
	revisions *revisionRepo
	tags      *tagRepo
	policies  *policyRepo
	sources   *sourceRepo
	settings  app.SettingsRepo
}

func (t *fakeTx) Models() app.ModelRepo       { return t.models }
func (t *fakeTx) Revisions() app.RevisionRepo { return t.revisions }
func (t *fakeTx) Tags() app.TagRepo           { return t.tags }
func (t *fakeTx) Policies() app.PolicyRepo    { return t.policies }
func (t *fakeTx) Sources() app.SourceRepo     { return t.sources }
func (t *fakeTx) Settings() app.SettingsRepo  { return t.settings }

// ---- 可见性 stub --------------------------------------------------------

type stubVisibility struct {
	allow bool
	err   error
	calls int
}

func (s *stubVisibility) Visible(context.Context, app.Tx, domain.Principal, *domain.Model) (bool, error) {
	s.calls++
	return s.allow, s.err
}

// ---- 固定装置 -----------------------------------------------------------

const (
	tagNormal          domain.TagID = "tag-normal"
	tagExtra           domain.TagID = "tag-extra"
	tagSecret          domain.TagID = "tag-secret"
	tagAuthor          domain.TagID = "tag-author"
	tagRating          domain.TagID = "tag-rating"
	tagOtherRestricted domain.TagID = "tag-other-secret"

	groupSecret domain.GroupID = "g-secret"
	otherGroup  domain.GroupID = "g-other"

	modelID    domain.ModelID    = "m-1"
	model2ID   domain.ModelID    = "m-2"
	revisionID domain.RevisionID = "rev-1"

	sourceID domain.SourceID = "s-1"
)

type fixture struct {
	tx       *fakeTx
	svc      *catalog.Service
	vis      *stubVisibility
	settings *settingsRepo

	editor domain.Principal
	admin  domain.Principal
	viewer domain.Principal
}

func newFixture(t *testing.T, settingsAvailable bool) *fixture {
	t.Helper()

	models := map[domain.ModelID]*domain.Model{
		modelID: {
			ID:          modelID,
			SourceID:    sourceID,
			DisplayName: "Miku 小狐",
			State:       domain.ModelPublished,
			RowVersion:  3,
			CreatedAt:   testNow.Add(-time.Hour),
			UpdatedAt:   testNow.Add(-time.Hour),
		},
		model2ID: {
			ID:          model2ID,
			SourceID:    sourceID,
			DisplayName: "Kitsune",
			State:       domain.ModelPublished,
			RowVersion:  7,
			CreatedAt:   testNow.Add(-time.Hour),
			UpdatedAt:   testNow.Add(-time.Hour),
		},
	}
	sets := &settingsRepo{catalogEpoch: 5, policyEpoch: 2}

	tx := &fakeTx{
		models: &modelRepo{
			models:     models,
			tags:       map[domain.ModelID][]domain.Tag{modelID: {{ID: tagNormal, Type: domain.TagCustom}}},
			searchKeys: map[domain.ModelID]string{},
		},
		revisions: &revisionRepo{
			revisions: map[domain.RevisionID]*domain.ModelRevision{
				revisionID: {
					RevisionSummary: domain.RevisionSummary{
						ID:         revisionID,
						ModelID:    modelID,
						Generation: 4,
						CreatedAt:  testNow,
					},
				},
			},
		},
		tags: &tagRepo{tags: map[domain.TagID]domain.Tag{
			tagNormal: {ID: tagNormal, Type: domain.TagCustom, Name: "普通"},
			tagExtra:  {ID: tagExtra, Type: domain.TagCustom, Name: "附加"},
			tagSecret: {ID: tagSecret, Type: domain.TagCustom, Name: "机密"},
			tagAuthor: {ID: tagAuthor, Type: domain.TagAuthor, Name: "作者"},
			tagRating: {ID: tagRating, Type: domain.TagRating, Name: "全年龄"},
		}},
		policies: &policyRepo{policies: map[domain.TagID]domain.TagPolicy{
			tagSecret: {TagID: tagSecret, GroupIDs: []domain.GroupID{groupSecret}},
		}},
		sources: &sourceRepo{sources: map[domain.SourceID]domain.Source{
			sourceID: {ID: sourceID, Status: domain.SourceActive},
		}},
	}
	if settingsAvailable {
		tx.settings = sets
	}

	vis := &stubVisibility{allow: true}
	return &fixture{
		tx:       tx,
		svc:      catalog.New(catalog.Deps{Clock: fakeClock{now: testNow}, Visibility: vis}),
		vis:      vis,
		settings: sets,
		editor:   domain.Principal{UserID: "u-editor", Role: domain.RoleEditor, Active: true, Groups: []domain.GroupID{groupSecret}},
		admin:    domain.Principal{UserID: "u-admin", Role: domain.RoleAdmin, Active: true},
		viewer:   domain.Principal{UserID: "u-viewer", Role: domain.RoleViewer, Active: true},
	}
}

func strPtr(s string) *string { return &s }

func tagPtr(id domain.TagID) *domain.TagID { return &id }
