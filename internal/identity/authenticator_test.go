package identity

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// countingHasher 包装生产哈希器，用于观测「是否执行了完整校验」与
// 「校验是否发生在事务内」——两条都是防枚举/防锁表的行为要求。
type countingHasher struct {
	inner app.PasswordHasher

	mu        sync.Mutex
	verifies  int
	lastHash  string
	onVerify  func()
	maxTxOpen int
	store     *fakeStore
}

func newCountingHasher(store *fakeStore) *countingHasher {
	return &countingHasher{inner: NewHasher(), store: store}
}

func (h *countingHasher) Hash(password string) (string, error) { return h.inner.Hash(password) }

func (h *countingHasher) Verify(hash, password string) (bool, error) {
	h.mu.Lock()
	h.verifies++
	h.lastHash = hash
	hook := h.onVerify
	store := h.store
	h.mu.Unlock()

	if store != nil {
		open := store.openTx()
		h.mu.Lock()
		if open > h.maxTxOpen {
			h.maxTxOpen = open
		}
		h.mu.Unlock()
	}
	if hook != nil {
		hook()
	}
	return h.inner.Verify(hash, password)
}

func (h *countingHasher) verifyCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.verifies
}

func (h *countingHasher) lastVerifiedHash() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastHash
}

func (h *countingHasher) maxOpenTxDuringVerify() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.maxTxOpen
}

func newTestAuthenticator(t *testing.T, store *fakeStore, clock *fixedClock) (*Authenticator, *countingHasher) {
	t.Helper()
	hasher := newCountingHasher(store)
	auth := NewAuthenticator(store, hasher, NewSessionIssuer(), clock)
	return auth, hasher
}

func TestAuthenticateIssuesSessionAndReturnsPrincipal(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	const (
		groupA = domain.GroupID("g-a")
		groupB = domain.GroupID("g-b")
	)
	store.identities.put(
		mustUserPassword(t, "alice", "pw-alice", domain.RoleEditor, true, groupA, groupB),
		groupA, groupB,
	)

	auth, _ := newTestAuthenticator(t, store, clock)

	res, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v, want nil", err)
	}

	if res.Token == "" {
		t.Fatal("Authenticate() token is empty")
	}
	if res.ExpiresAt != clock.Now().Add(DefaultSessionTTL) {
		t.Errorf("ExpiresAt = %v, want %v", res.ExpiresAt, clock.Now().Add(DefaultSessionTTL))
	}

	p := res.Principal
	if p.Username != "alice" {
		t.Errorf("Principal.Username = %q, want alice", p.Username)
	}
	if p.Role != domain.RoleEditor {
		t.Errorf("Principal.Role = %q, want editor", p.Role)
	}
	if !p.Active {
		t.Error("Principal.Active = false, want true")
	}
	if len(p.Groups) != 2 || !p.HasGroup(groupA) || !p.HasGroup(groupB) {
		t.Errorf("Principal.Groups = %v, want [%s %s]", p.Groups, groupA, groupB)
	}
	if p.PolicyEpoch != 7 {
		t.Errorf("Principal.PolicyEpoch = %d, want 7 (from settings)", p.PolicyEpoch)
	}

	// 会话只保存摘要：明文令牌绝不落库。
	sessions := store.sessions.all()
	if len(sessions) != 1 {
		t.Fatalf("stored sessions = %d, want 1", len(sessions))
	}
	wantDigest := NewSessionIssuer().Digest(res.Token)
	if !bytes.Equal(sessions[0].TokenHash, wantDigest) {
		t.Errorf("stored TokenHash = %x, want sha256(token) = %x", sessions[0].TokenHash, wantDigest)
	}
	if len(sessions[0].TokenHash) != 32 {
		t.Errorf("stored TokenHash length = %d, want 32", len(sessions[0].TokenHash))
	}
	if bytes.Contains(sessions[0].TokenHash, []byte(res.Token)) {
		t.Error("stored TokenHash contains the plaintext token")
	}
	if sessions[0].UserID != p.UserID {
		t.Errorf("stored session UserID = %q, want %q", sessions[0].UserID, p.UserID)
	}
	if !sessions[0].ExpiresAt.Equal(res.ExpiresAt) {
		t.Errorf("stored session ExpiresAt = %v, want %v", sessions[0].ExpiresAt, res.ExpiresAt)
	}
}

func TestAuthenticateRejectsWrongPassword(t *testing.T) {
	store := newFakeStore()
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, _ := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))

	_, err := auth.Authenticate(context.Background(), "alice", "not-the-password")
	if !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Authenticate(wrong password) error = %v, want domain.ErrUnauthorized", err)
	}
	if n := store.sessions.createdCount(); n != 0 {
		t.Errorf("sessions created for failed login = %d, want 0", n)
	}
}

func TestAuthenticateRejectsUnknownUserWithoutLeakingExistence(t *testing.T) {
	store := newFakeStore()
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, hasher := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))

	_, err := auth.Authenticate(context.Background(), "nobody", "pw-nobody")
	if !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Authenticate(unknown user) error = %v, want domain.ErrUnauthorized", err)
	}
	if hasher.verifyCount() != 1 {
		t.Errorf("hasher Verify calls for unknown user = %d, want 1 (dummy verify against timing enumeration)", hasher.verifyCount())
	}
	if hasher.lastVerifiedHash() == "" {
		t.Error("unknown-user path verified an empty hash; want a dummy Argon2id hash so cost matches")
	}
	if n := store.sessions.createdCount(); n != 0 {
		t.Errorf("sessions created for unknown user = %d, want 0", n)
	}
}

func TestAuthenticateRejectsInactiveUser(t *testing.T) {
	store := newFakeStore()
	store.identities.put(mustUserPassword(t, "bob", "pw-bob", domain.RoleEditor, false))

	auth, _ := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))

	_, err := auth.Authenticate(context.Background(), "bob", "pw-bob")
	if !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Authenticate(inactive) error = %v, want domain.ErrUnauthorized", err)
	}
	if n := store.sessions.createdCount(); n != 0 {
		t.Errorf("sessions created for inactive user = %d, want 0", n)
	}
}

// 登录要读用户、算 Argon2id（每个正确哈希约上百毫秒）、再写会话。
// 计算若发生在事务内，SQLite 单写库会被登录锁住；所以校验必须在事务之外。
func TestAuthenticateHashesOutsideTransaction(t *testing.T) {
	store := newFakeStore()
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, hasher := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))
	if _, err := auth.Authenticate(context.Background(), "alice", "pw-alice"); err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	if got := hasher.maxOpenTxDuringVerify(); got != 0 {
		t.Errorf("hasher.Verify ran with %d open transactions, want 0 (do not hold the write lock while hashing)", got)
	}
}

func TestAuthenticatePropagatesStoreFailure(t *testing.T) {
	store := newFakeStore()
	store.identities.lookupErr = errors.New("db unavailable")

	auth, _ := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))

	_, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err == nil {
		t.Fatal("Authenticate() error = nil, want a store error")
	}
	if errors.Is(err, domain.ErrUnauthorized) {
		t.Errorf("Authenticate() error = %v, want the underlying store error rather than ErrUnauthorized", err)
	}
}

func TestPrincipalResolvesIssuedToken(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	const groupA = domain.GroupID("g-a")
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleEditor, true), groupA)

	auth, _ := newTestAuthenticator(t, store, clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}

	p, err := auth.Principal(context.Background(), login.Token)
	if err != nil {
		t.Fatalf("Principal() error = %v, want nil", err)
	}
	if p.UserID != login.Principal.UserID || p.Role != domain.RoleEditor {
		t.Errorf("Principal() = %+v, want user %q role editor", p, login.Principal.UserID)
	}
	if len(p.Groups) != 1 || !p.HasGroup(groupA) {
		t.Errorf("Principal().Groups = %v, want [%s]", p.Groups, groupA)
	}
	if p.PolicyEpoch != 7 {
		t.Errorf("Principal().PolicyEpoch = %d, want 7", p.PolicyEpoch)
	}
}

func TestPrincipalRejectsUnknownOrEmptyToken(t *testing.T) {
	store := newFakeStore()
	auth, _ := newTestAuthenticator(t, store, newFixedClock(time.Now().UTC()))

	for _, token := range []string{"", "never-issued"} {
		if _, err := auth.Principal(context.Background(), token); !errors.Is(err, domain.ErrUnauthorized) {
			t.Errorf("Principal(%q) error = %v, want domain.ErrUnauthorized", token, err)
		}
	}
}

func TestPrincipalRejectsExpiredSessionAndDropsIt(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, _ := newTestAuthenticator(t, store, clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}

	clock.advance(DefaultSessionTTL + time.Minute)

	if _, err := auth.Principal(context.Background(), login.Token); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Principal(expired) error = %v, want domain.ErrUnauthorized", err)
	}
	if store.sessions.has(NewSessionIssuer().Digest(login.Token)) {
		t.Error("expired session is still stored, want it deleted")
	}
}

func TestPrincipalRejectsDeactivatedAccount(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	user := mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true)
	store.identities.put(user)

	auth, _ := newTestAuthenticator(t, store, clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}

	// 管理员在会话存活期间禁用账户（§10 并发撤权）。
	disabled := user
	disabled.Active = false
	store.identities.put(disabled)

	if _, err := auth.Principal(context.Background(), login.Token); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Principal(deactivated) error = %v, want domain.ErrUnauthorized", err)
	}
}

func TestPrincipalRefreshesLastSeenAtMostOncePerInterval(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, _ := newTestAuthenticator(t, store, clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	digest := NewSessionIssuer().Digest(login.Token)

	if _, err := auth.Principal(context.Background(), login.Token); err != nil {
		t.Fatalf("Principal() error = %v", err)
	}
	if n := store.sessions.touchedCount(); n != 0 {
		t.Errorf("touched sessions within refresh interval = %d, want 0 (avoid a write per request)", n)
	}

	clock.advance(DefaultLastSeenRefresh + time.Second)
	if _, err := auth.Principal(context.Background(), login.Token); err != nil {
		t.Fatalf("Principal() error = %v", err)
	}
	if n := store.sessions.touchedCount(); n != 1 {
		t.Fatalf("touched sessions after refresh interval = %d, want 1", n)
	}
	sess, err := store.sessions.ByTokenHash(context.Background(), digest)
	if err != nil {
		t.Fatalf("ByTokenHash() error = %v", err)
	}
	if !sess.LastSeenAt.Equal(clock.Now()) {
		t.Errorf("LastSeenAt = %v, want %v", sess.LastSeenAt, clock.Now())
	}
}

func TestLogoutDeletesSessionAndIsIdempotent(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth, _ := newTestAuthenticator(t, store, clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}

	if err := auth.Logout(context.Background(), login.Token); err != nil {
		t.Fatalf("Logout() error = %v, want nil", err)
	}
	if store.sessions.has(NewSessionIssuer().Digest(login.Token)) {
		t.Error("Logout() left the session stored")
	}
	if _, err := auth.Principal(context.Background(), login.Token); !errors.Is(err, domain.ErrUnauthorized) {
		t.Errorf("Principal() after Logout error = %v, want domain.ErrUnauthorized", err)
	}

	// 重复登出不应报错（Cookie 可能已被清除后再次提交）。
	if err := auth.Logout(context.Background(), login.Token); err != nil {
		t.Fatalf("second Logout() error = %v, want nil", err)
	}
}

func TestNewAuthenticatorDefaultsAreApplied(t *testing.T) {
	store := newFakeStore()
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	store.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth := NewAuthenticator(store, NewHasher(), NewSessionIssuer(), clock)

	if auth.SessionTTL != DefaultSessionTTL {
		t.Errorf("SessionTTL = %v, want %v", auth.SessionTTL, DefaultSessionTTL)
	}
	if auth.LastSeenRefresh != DefaultLastSeenRefresh {
		t.Errorf("LastSeenRefresh = %v, want %v", auth.LastSeenRefresh, DefaultLastSeenRefresh)
	}
}

type txCheckStore struct {
	*fakeStore
	lastTxErr error
}

func (s *txCheckStore) WithTx(ctx context.Context, fn func(context.Context, app.Tx) error) error {
	s.lastTxErr = s.fakeStore.WithTx(ctx, fn)
	return s.lastTxErr
}

// TestPrincipalExpiredSessionCommitsDeleteBeforeError 断言过期会话删除在 WithTx 正常提交后再返回 401，
// 防止真实 SQL 事务因回调返回 ErrUnauthorized 而把 DELETE 回滚。
func TestPrincipalExpiredSessionCommitsDeleteBeforeError(t *testing.T) {
	base := newFakeStore()
	store := &txCheckStore{fakeStore: base}
	clock := newFixedClock(time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
	base.identities.put(mustUserPassword(t, "alice", "pw-alice", domain.RoleViewer, true))

	auth := NewAuthenticator(store, NewHasher(), NewSessionIssuer(), clock)
	login, err := auth.Authenticate(context.Background(), "alice", "pw-alice")
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}

	clock.advance(DefaultSessionTTL + time.Second)
	_, err = auth.Principal(context.Background(), login.Token)
	if !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Principal() error = %v, want ErrUnauthorized", err)
	}
	if store.lastTxErr != nil {
		t.Fatalf("WithTx returned %v; returning non-nil rolls back expired session deletion in SQL", store.lastTxErr)
	}
	if base.sessions.has(NewSessionIssuer().Digest(login.Token)) {
		t.Fatal("expired session was not deleted")
	}
}
