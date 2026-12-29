package policy

import (
	"context"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件是 policy 测试用的最小 app.Tx 桩：只实现判定路径用到的仓储，
// 其余方法显式 panic，避免生产代码悄悄依赖未覆盖的仓储。
// 刻意不依赖 internal/persistence/sqlite（并行开发中）。

type fakeTx struct {
	identities *fakeIdentityRepo
	policies   *fakePolicyRepo
	sources    *fakeSourceRepo
	settings   *fakeSettingsRepo
}

func newFakeTx() *fakeTx {
	return &fakeTx{
		identities: newFakeIdentityRepo(),
		policies:   newFakePolicyRepo(),
		sources:    newFakeSourceRepo(),
		settings:   &fakeSettingsRepo{policyEpoch: 3, catalogEpoch: 9},
	}
}

func (t *fakeTx) Identities() app.IdentityRepo { return t.identities }
func (t *fakeTx) Policies() app.PolicyRepo     { return t.policies }
func (t *fakeTx) Sources() app.SourceRepo      { return t.sources }
func (t *fakeTx) Settings() app.SettingsRepo   { return t.settings }

func (t *fakeTx) Models() app.ModelRepo       { panic("policy tests must not touch Models") }
func (t *fakeTx) Sessions() app.SessionRepo   { panic("policy tests must not touch Sessions") }
func (t *fakeTx) Revisions() app.RevisionRepo { panic("policy tests must not touch Revisions") }
func (t *fakeTx) Groups() app.GroupRepo       { panic("policy tests must not touch Groups") }
func (t *fakeTx) Tags() app.TagRepo           { panic("policy tests must not touch Tags") }
func (t *fakeTx) Roots() app.RootRepo         { panic("policy tests must not touch Roots") }
func (t *fakeTx) Jobs() app.JobRepo           { panic("policy tests must not touch Jobs") }
func (t *fakeTx) Artifacts() app.ArtifactRepo { panic("policy tests must not touch Artifacts") }
func (t *fakeTx) Audit() app.AuditRepo        { panic("policy tests must not touch Audit") }

// ---- IdentityRepo（只用到组）---------------------------------------------

type fakeIdentityRepo struct {
	mu     sync.Mutex
	groups map[domain.UserID][]domain.GroupID
	err    error
	lookup int
}

func newFakeIdentityRepo() *fakeIdentityRepo {
	return &fakeIdentityRepo{groups: map[domain.UserID][]domain.GroupID{}}
}

func (r *fakeIdentityRepo) setGroups(userID domain.UserID, groups ...domain.GroupID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.groups[userID] = groups
}

func (r *fakeIdentityRepo) GroupsOfUser(_ context.Context, userID domain.UserID) ([]domain.GroupID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookup++
	if r.err != nil {
		return nil, r.err
	}
	return append([]domain.GroupID(nil), r.groups[userID]...), nil
}

func (r *fakeIdentityRepo) lookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookup
}

func (r *fakeIdentityRepo) UserByID(context.Context, domain.UserID) (*domain.User, error) {
	panic("policy tests must not look up users directly")
}
func (r *fakeIdentityRepo) UserByUsername(context.Context, string) (*domain.User, error) {
	panic("policy tests must not look up users directly")
}
func (r *fakeIdentityRepo) CreateUser(context.Context, domain.User) error { panic("unused") }
func (r *fakeIdentityRepo) UpdateUserRole(context.Context, domain.UserID, domain.Role, int64, time.Time) (int64, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) UpdateUserActive(context.Context, domain.UserID, bool, int64, time.Time) (int64, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) UpdateUserPassword(context.Context, domain.UserID, string, time.Time) error {
	panic("unused")
}
func (r *fakeIdentityRepo) ListUsers(context.Context, domain.UserID, int) ([]domain.User, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) GroupByID(context.Context, domain.GroupID) (*domain.Group, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) GroupByName(context.Context, string) (*domain.Group, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) CreateGroup(context.Context, domain.Group) error { panic("unused") }
func (r *fakeIdentityRepo) ListGroups(context.Context, int) ([]domain.Group, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) MembersOfGroup(context.Context, domain.GroupID) ([]domain.UserID, error) {
	panic("unused")
}
func (r *fakeIdentityRepo) AddMember(context.Context, domain.GroupID, domain.UserID) error {
	panic("unused")
}
func (r *fakeIdentityRepo) RemoveMember(context.Context, domain.GroupID, domain.UserID) error {
	panic("unused")
}

// ---- PolicyRepo -----------------------------------------------------------

type fakePolicyRepo struct {
	mu       sync.Mutex
	policies map[domain.TagID]domain.TagPolicy
	err      error
	allCalls int
}

func newFakePolicyRepo() *fakePolicyRepo {
	return &fakePolicyRepo{policies: map[domain.TagID]domain.TagPolicy{}}
}

func (r *fakePolicyRepo) set(tagID domain.TagID, groups ...domain.GroupID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if groups == nil {
		groups = []domain.GroupID{}
	}
	r.policies[tagID] = domain.TagPolicy{
		TagID:     tagID,
		GroupIDs:  groups,
		UpdatedAt: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
	}
}

func (r *fakePolicyRepo) All(context.Context) ([]domain.TagPolicy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.allCalls++
	if r.err != nil {
		return nil, r.err
	}
	out := make([]domain.TagPolicy, 0, len(r.policies))
	for _, p := range r.policies {
		cp := p
		cp.GroupIDs = append([]domain.GroupID(nil), p.GroupIDs...)
		out = append(out, cp)
	}
	return out, nil
}

func (r *fakePolicyRepo) ForTag(_ context.Context, tagID domain.TagID) (*domain.TagPolicy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	p, ok := r.policies[tagID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := p
	cp.GroupIDs = append([]domain.GroupID(nil), p.GroupIDs...)
	return &cp, nil
}

func (r *fakePolicyRepo) Set(context.Context, domain.TagID, []domain.GroupID, time.Time) error {
	panic("unused")
}

// SetIfMatch 与 Set 一样在本包里"不该被用到"：策略**写入**的语义（条件写、412）由
// internal/app 与两个适配器的用例覆盖。显式 panic 而不是静默成功，避免"用例偷偷用了
// 写入端口却看不出语义对不对"。
func (r *fakePolicyRepo) SetIfMatch(context.Context, domain.TagID, []domain.GroupID, *int64, time.Time) (bool, error) {
	panic("unused")
}

func (r *fakePolicyRepo) Delete(context.Context, domain.TagID) error { panic("unused") }

func (r *fakePolicyRepo) allQueries() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.allCalls
}

// ---- SourceRepo（只用到 Get）---------------------------------------------

type fakeSourceRepo struct {
	mu      sync.Mutex
	sources map[domain.SourceID]domain.Source
	err     error
}

func newFakeSourceRepo() *fakeSourceRepo {
	return &fakeSourceRepo{sources: map[domain.SourceID]domain.Source{}}
}

func (r *fakeSourceRepo) set(id domain.SourceID, status domain.SourceStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources[id] = domain.Source{
		ID:     id,
		RootID: "root-1",
		Status: status,
	}
}

func (r *fakeSourceRepo) Get(_ context.Context, id domain.SourceID) (*domain.Source, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return nil, r.err
	}
	s, ok := r.sources[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := s
	return &cp, nil
}

func (r *fakeSourceRepo) ByPath(context.Context, domain.RootID, string) (*domain.Source, error) {
	panic("unused")
}
func (r *fakeSourceRepo) ListByRoot(context.Context, domain.RootID) ([]domain.Source, error) {
	panic("unused")
}
func (r *fakeSourceRepo) Upsert(context.Context, domain.Source) (*domain.Source, error) {
	panic("unused")
}
func (r *fakeSourceRepo) MarkMissingNotSeen(context.Context, domain.RootID, int64, time.Time) (int64, error) {
	panic("unused")
}
func (r *fakeSourceRepo) SetStatus(context.Context, domain.SourceID, domain.SourceStatus, time.Time) error {
	panic("unused")
}

// ---- SettingsRepo ---------------------------------------------------------

type fakeSettingsRepo struct {
	mu           sync.Mutex
	policyEpoch  int64
	catalogEpoch int64
	err          error
}

func (r *fakeSettingsRepo) Epochs(context.Context) (int64, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.policyEpoch, r.catalogEpoch, r.err
}

func (r *fakeSettingsRepo) BumpPolicy(context.Context, time.Time) error  { panic("unused") }
func (r *fakeSettingsRepo) BumpCatalog(context.Context, time.Time) error { panic("unused") }

// ---- 构造辅助 -------------------------------------------------------------

func viewer(groups ...domain.GroupID) domain.Principal {
	return domain.Principal{
		UserID:      "u-viewer",
		Username:    "viewer",
		Role:        domain.RoleViewer,
		Active:      true,
		Groups:      groups,
		PolicyEpoch: 3,
	}
}

func admin(groups ...domain.GroupID) domain.Principal {
	p := viewer(groups...)
	p.UserID = "u-admin"
	p.Username = "admin"
	p.Role = domain.RoleAdmin
	return p
}

func editor(groups ...domain.GroupID) domain.Principal {
	p := viewer(groups...)
	p.UserID = "u-editor"
	p.Username = "editor"
	p.Role = domain.RoleEditor
	return p
}

// publishedModel 返回一个已发布、来源 active 的模型。
func publishedModel(tx *fakeTx, sourceID domain.SourceID) *domain.Model {
	tx.sources.set(sourceID, domain.SourceActive)
	return &domain.Model{
		ID:                  "m-1",
		SourceID:            sourceID,
		DisplayName:         "model one",
		State:               domain.ModelPublished,
		PublishedRevisionID: "r-1",
	}
}

func tag(id domain.TagID) domain.Tag {
	return domain.Tag{ID: id, Type: domain.TagCustom, Name: string(id), Canonical: string(id)}
}

// Rename 更新假仓储里的相对路径（接口补齐用；policy 测试不涉及改名）。
func (r *fakeSourceRepo) Rename(ctx context.Context, id domain.SourceID, newRelPath string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	src, ok := r.sources[id]
	if !ok {
		return domain.ErrNotFound
	}
	src.RelPath = newRelPath
	r.sources[id] = src
	return nil
}
