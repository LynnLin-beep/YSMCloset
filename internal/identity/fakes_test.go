package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件提供 identity 测试用的最小 app.Store / app.Tx 桩：
// 只实现认证路径真正用到的仓储方法，其余显式 panic，防止生产代码
// 意外依赖测试桩没覆盖的仓储（不依赖 internal/persistence/sqlite）。

var errStubUnimplemented = errors.New("stub: method not used by identity tests")

type fakeStore struct {
	identities *fakeIdentityRepo
	sessions   *fakeSessionRepo
	settings   *fakeSettingsRepo

	mu      sync.Mutex
	txCount int
	txOpen  int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		identities: newFakeIdentityRepo(),
		sessions:   newFakeSessionRepo(),
		settings:   &fakeSettingsRepo{policyEpoch: 7, catalogEpoch: 11},
	}
}

func (s *fakeStore) WithTx(ctx context.Context, fn func(context.Context, app.Tx) error) error {
	s.mu.Lock()
	s.txCount++
	s.txOpen++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.txOpen--
		s.mu.Unlock()
	}()
	return fn(ctx, &fakeTx{store: s})
}

// openTx 返回当前并发打开的（伪）事务数，用于断言慢操作不在事务内。
func (s *fakeStore) openTx() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txOpen
}

func (s *fakeStore) Close() error { return nil }

func (s *fakeStore) transactions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txCount
}

type fakeTx struct{ store *fakeStore }

func (t *fakeTx) Identities() app.IdentityRepo { return t.store.identities }
func (t *fakeTx) Sessions() app.SessionRepo    { return t.store.sessions }
func (t *fakeTx) Settings() app.SettingsRepo   { return t.store.settings }

func (t *fakeTx) Models() app.ModelRepo       { panic("identity tests must not touch Models") }
func (t *fakeTx) Revisions() app.RevisionRepo { panic("identity tests must not touch Revisions") }
func (t *fakeTx) Groups() app.GroupRepo       { panic("identity tests must not touch Groups") }
func (t *fakeTx) Tags() app.TagRepo           { panic("identity tests must not touch Tags") }
func (t *fakeTx) Policies() app.PolicyRepo    { panic("identity tests must not touch Policies") }
func (t *fakeTx) Roots() app.RootRepo         { panic("identity tests must not touch Roots") }
func (t *fakeTx) Sources() app.SourceRepo     { panic("identity tests must not touch Sources") }
func (t *fakeTx) Jobs() app.JobRepo           { panic("identity tests must not touch Jobs") }
func (t *fakeTx) Artifacts() app.ArtifactRepo { panic("identity tests must not touch Artifacts") }
func (t *fakeTx) Audit() app.AuditRepo        { panic("identity tests must not touch Audit") }

// ---- IdentityRepo ---------------------------------------------------------

type fakeIdentityRepo struct {
	mu        sync.Mutex
	byName    map[string]*domain.User
	byID      map[domain.UserID]*domain.User
	groups    map[domain.UserID][]domain.GroupID
	lookupErr error // 注入非 ErrNotFound 的仓储错误
}

func newFakeIdentityRepo() *fakeIdentityRepo {
	return &fakeIdentityRepo{
		byName: map[string]*domain.User{},
		byID:   map[domain.UserID]*domain.User{},
		groups: map[domain.UserID][]domain.GroupID{},
	}
}

func (r *fakeIdentityRepo) put(u domain.User, groups ...domain.GroupID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byName[u.Username] = &u
	r.byID[u.ID] = &u
	r.groups[u.ID] = append([]domain.GroupID(nil), groups...)
}

func (r *fakeIdentityRepo) UserByUsername(_ context.Context, username string) (*domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	u, ok := r.byName[username]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

func (r *fakeIdentityRepo) UserByID(_ context.Context, id domain.UserID) (*domain.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	u, ok := r.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

func (r *fakeIdentityRepo) GroupsOfUser(_ context.Context, userID domain.UserID) ([]domain.GroupID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lookupErr != nil {
		return nil, r.lookupErr
	}
	return append([]domain.GroupID(nil), r.groups[userID]...), nil
}

func (r *fakeIdentityRepo) CreateUser(context.Context, domain.User) error {
	return errStubUnimplemented
}
func (r *fakeIdentityRepo) UpdateUserRole(context.Context, domain.UserID, domain.Role, int64, time.Time) (int64, error) {
	return 0, errStubUnimplemented
}
func (r *fakeIdentityRepo) UpdateUserActive(context.Context, domain.UserID, bool, int64, time.Time) (int64, error) {
	return 0, errStubUnimplemented
}
func (r *fakeIdentityRepo) UpdateUserPassword(context.Context, domain.UserID, string, time.Time) error {
	return errStubUnimplemented
}
func (r *fakeIdentityRepo) ListUsers(context.Context, domain.UserID, int) ([]domain.User, error) {
	return nil, errStubUnimplemented
}
func (r *fakeIdentityRepo) GroupByID(context.Context, domain.GroupID) (*domain.Group, error) {
	return nil, errStubUnimplemented
}
func (r *fakeIdentityRepo) GroupByName(context.Context, string) (*domain.Group, error) {
	return nil, errStubUnimplemented
}
func (r *fakeIdentityRepo) CreateGroup(context.Context, domain.Group) error {
	return errStubUnimplemented
}
func (r *fakeIdentityRepo) ListGroups(context.Context, int) ([]domain.Group, error) {
	return nil, errStubUnimplemented
}
func (r *fakeIdentityRepo) MembersOfGroup(context.Context, domain.GroupID) ([]domain.UserID, error) {
	return nil, errStubUnimplemented
}
func (r *fakeIdentityRepo) AddMember(context.Context, domain.GroupID, domain.UserID) error {
	return errStubUnimplemented
}
func (r *fakeIdentityRepo) RemoveMember(context.Context, domain.GroupID, domain.UserID) error {
	return errStubUnimplemented
}

// ---- SessionRepo ----------------------------------------------------------

// fakeSessionRepo 只保存 domain.Session（含 TokenHash），用于断言明文令牌不落库。
type fakeSessionRepo struct {
	mu       sync.Mutex
	sessions map[string]domain.Session
	created  []domain.Session
	touched  []domain.Session
	deleted  [][]byte
}

func newFakeSessionRepo() *fakeSessionRepo {
	return &fakeSessionRepo{sessions: map[string]domain.Session{}}
}

func (r *fakeSessionRepo) Create(_ context.Context, s domain.Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := s
	cp.TokenHash = append([]byte(nil), s.TokenHash...)
	r.sessions[string(s.TokenHash)] = cp
	r.created = append(r.created, cp)
	return nil
}

func (r *fakeSessionRepo) ByTokenHash(_ context.Context, tokenHash []byte) (*domain.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[string(tokenHash)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := s
	cp.TokenHash = append([]byte(nil), s.TokenHash...)
	return &cp, nil
}

func (r *fakeSessionRepo) Touch(_ context.Context, tokenHash []byte, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[string(tokenHash)]
	if !ok {
		return domain.ErrNotFound
	}
	s.LastSeenAt = at
	r.sessions[string(tokenHash)] = s
	r.touched = append(r.touched, s)
	return nil
}

func (r *fakeSessionRepo) Delete(_ context.Context, tokenHash []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.sessions[string(tokenHash)]; !ok {
		return domain.ErrNotFound
	}
	delete(r.sessions, string(tokenHash))
	r.deleted = append(r.deleted, append([]byte(nil), tokenHash...))
	return nil
}

func (r *fakeSessionRepo) DeleteExpired(context.Context, time.Time) (int64, error) {
	return 0, errStubUnimplemented
}

func (r *fakeSessionRepo) DeleteByUser(context.Context, domain.UserID) (int64, error) {
	return 0, errStubUnimplemented
}

func (r *fakeSessionRepo) createdCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.created)
}

func (r *fakeSessionRepo) all() []domain.Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s)
	}
	return out
}

func (r *fakeSessionRepo) has(tokenHash []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.sessions[string(tokenHash)]
	return ok
}

func (r *fakeSessionRepo) touchedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.touched)
}

// ---- SettingsRepo ---------------------------------------------------------

type fakeSettingsRepo struct {
	mu           sync.Mutex
	policyEpoch  int64
	catalogEpoch int64
}

func (r *fakeSettingsRepo) Epochs(context.Context) (int64, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.policyEpoch, r.catalogEpoch, nil
}

func (r *fakeSettingsRepo) BumpPolicy(_ context.Context, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.policyEpoch++
	return nil
}

func (r *fakeSettingsRepo) BumpCatalog(_ context.Context, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.catalogEpoch++
	return nil
}

// ---- 测试辅助 -------------------------------------------------------------

// fixedClock 是可注入时钟。
type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFixedClock(t time.Time) *fixedClock { return &fixedClock{now: t} }

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// mustHash 用生产哈希器生成 PHC 字符串（测试内不复制算法）。
func mustHash(t interface{ Fatalf(string, ...any) }, password string) string {
	hash, err := NewHasher().Hash(password)
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	return hash
}

func mustUserPassword(t interface{ Fatalf(string, ...any) }, username, password string, role domain.Role, active bool, groups ...domain.GroupID) domain.User {
	return domain.User{
		ID:           domain.UserID(fmt.Sprintf("u-%s", username)),
		Username:     username,
		PasswordHash: mustHash(t, password),
		Role:         role,
		Active:       active,
		RowVersion:   1,
		CreatedAt:    time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
		UpdatedAt:    time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
	}
}
