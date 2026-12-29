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

// 会话策略默认值。可在构造后按部署需要调整字段。
const (
	// DefaultSessionTTL 是会话绝对存活时间（设计稿未指定，取运维友好的 12h）。
	DefaultSessionTTL = 12 * time.Hour
	// DefaultLastSeenRefresh 是 last_seen_at 的最小刷新间隔：避免每个请求一次写。
	DefaultLastSeenRefresh = 5 * time.Minute
)

// dummyPHC 是「用户不存在」时用于支付同等 Argon2id 成本的固定哈希。
// 盐与键值无关紧要（比较必然失败），参数需与 NewHasher 一致（m=64 MiB,t=3,p=2）。
const dummyPHC = "$argon2id$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// Authenticator 是登录用例的薄实现：用户名+口令 → 校验 → 签发会话。
//
// 它不感知 HTTP：Cookie 下发、CSRF、限速属于 httpapi；策略与角色授权属于
// internal/policy。lead 在 internal/app 组装 Service 时只调用下列方法。
//
// 事务边界（重要）：
//   - 读取账户与校验口令都在事务之外完成；Argon2id 单次约 0.1–0.2 s，
//     放进事务会长时间占住 SQLite 单写锁。
//   - 写会话时另开一个事务，并在同一事务内重读账户，缩小「禁用/删除账户」
//     与登录并发时的窗口（设计稿 §10 并发撤权）。
type Authenticator struct {
	Store  app.Store
	Hasher app.PasswordHasher
	Issuer app.SessionIssuer
	Clock  app.Clock

	// SessionTTL 是会话存活时间；零值同 DefaultSessionTTL。
	SessionTTL time.Duration
	// LastSeenRefresh 是 last_seen_at 最小刷新间隔；零值同 DefaultLastSeenRefresh。
	LastSeenRefresh time.Duration

	dummyOnce sync.Once
	dummy     string
}

// NewAuthenticator 返回登录/会话用例实现。参数必须非 nil。
func NewAuthenticator(store app.Store, hasher app.PasswordHasher, issuer app.SessionIssuer, clock app.Clock) *Authenticator {
	return &Authenticator{
		Store:           store,
		Hasher:          hasher,
		Issuer:          issuer,
		Clock:           clock,
		SessionTTL:      DefaultSessionTTL,
		LastSeenRefresh: DefaultLastSeenRefresh,
	}
}

// Authenticate 校验用户名与口令，成功时在同一事务内落库会话并返回主体。
//
// 失败一律返回 domain.ErrUnauthorized（用户不存在、口令错误、账户禁用不可区分）；
// 仓储错误按原样返回，由 httpapi 映射为 500 而不回显内部文本。
func (a *Authenticator) Authenticate(ctx context.Context, username, password string) (*app.LoginResult, error) {
	user, err := a.userByUsername(ctx, username)
	if err != nil {
		return nil, err
	}

	// 无论用户是否存在都执行一次完整 Argon2id：耗时不能成为用户枚举信号。
	hash := a.dummyPasswordHash()
	if user != nil {
		hash = user.PasswordHash
	}

	ok, verifyErr := a.Hasher.Verify(hash, password)
	if user != nil && verifyErr != nil {
		// 持久化哈希不可解析属服务端数据错误：失败关闭，但不冒充 401。
		return nil, fmt.Errorf("identity: password hash for user %q is unusable: %w", user.Username, verifyErr)
	}
	if user == nil || !ok || !user.Active {
		return nil, domain.ErrUnauthorized
	}

	token, digest, err := a.Issuer.Issue()
	if err != nil {
		return nil, err
	}

	now := a.now()
	session := domain.Session{
		TokenHash:  digest,
		UserID:     user.ID,
		CreatedAt:  now,
		ExpiresAt:  now.Add(a.sessionTTL()),
		LastSeenAt: now,
	}

	var principal domain.Principal
	err = a.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		// 与写会话同一事务：账户可能刚被禁用/删除。
		fresh, err := tx.Identities().UserByID(ctx, user.ID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.ErrUnauthorized
			}
			return err
		}
		if !fresh.Active {
			return domain.ErrUnauthorized
		}

		groups, err := tx.Identities().GroupsOfUser(ctx, fresh.ID)
		if err != nil {
			return err
		}
		policyEpoch, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		if err := tx.Sessions().Create(ctx, session); err != nil {
			return err
		}

		principal = domain.Principal{
			UserID:      fresh.ID,
			Username:    fresh.Username,
			Role:        fresh.Role,
			Active:      fresh.Active,
			Groups:      normalizeGroups(groups),
			PolicyEpoch: policyEpoch,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &app.LoginResult{Token: token, ExpiresAt: session.ExpiresAt, Principal: principal}, nil
}

// Principal 用明文令牌换取主体（认证中间件入口）。令牌无效、会话过期或
// 账户已禁用/删除都返回 domain.ErrUnauthorized；过期会话在判定时一并删除。
func (a *Authenticator) Principal(ctx context.Context, token string) (*domain.Principal, error) {
	if token == "" {
		return nil, domain.ErrUnauthorized
	}

	digest := a.Issuer.Digest(token)
	now := a.now()

	var (
		principal domain.Principal
		expired   bool
	)
	err := a.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		session, err := tx.Sessions().ByTokenHash(ctx, digest)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.ErrUnauthorized
			}
			return err
		}
		if !session.ExpiresAt.After(now) {
			// 先提交 Delete 再返回 ErrUnauthorized：若在回调内直接返回错误，
			// SQL 事务会回滚，导致过期会话永远删不掉。
			if err := tx.Sessions().Delete(ctx, digest); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			expired = true
			return nil
		}

		user, err := tx.Identities().UserByID(ctx, session.UserID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.ErrUnauthorized
			}
			return err
		}
		if !user.Active {
			return domain.ErrUnauthorized
		}

		groups, err := tx.Identities().GroupsOfUser(ctx, user.ID)
		if err != nil {
			return err
		}
		policyEpoch, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}

		// 节流：同一会话每个刷新间隔最多一次写。
		if now.Sub(session.LastSeenAt) >= a.lastSeenRefresh() {
			if err := tx.Sessions().Touch(ctx, digest, now); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
		}

		principal = domain.Principal{
			UserID:      user.ID,
			Username:    user.Username,
			Role:        user.Role,
			Active:      user.Active,
			Groups:      normalizeGroups(groups),
			PolicyEpoch: policyEpoch,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if expired {
		return nil, domain.ErrUnauthorized
	}
	return &principal, nil
}

// Logout 删除令牌对应的会话；令牌无效或已删除时不报错（幂等）。
func (a *Authenticator) Logout(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}

	digest := a.Issuer.Digest(token)
	return a.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Sessions().Delete(ctx, digest); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		return nil
	})
}

// userByUsername 读账户；不存在返回 (nil, nil)，其余错误透传。
func (a *Authenticator) userByUsername(ctx context.Context, username string) (*domain.User, error) {
	var user *domain.User
	err := a.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		got, err := tx.Identities().UserByUsername(ctx, username)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		user = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return user, nil
}

// dummyPasswordHash 惰性生成与生产参数一致的假哈希（仅首次需要）。
func (a *Authenticator) dummyPasswordHash() string {
	a.dummyOnce.Do(func() {
		hash, err := a.Hasher.Hash("ysmcloset-dummy-password-for-timing-equalization")
		if err != nil {
			a.dummy = dummyPHC
			return
		}
		a.dummy = hash
	})
	return a.dummy
}

func (a *Authenticator) now() time.Time {
	if a.Clock == nil {
		return domain.Time(time.Now())
	}
	return domain.Time(a.Clock.Now())
}

func (a *Authenticator) sessionTTL() time.Duration {
	if a.SessionTTL > 0 {
		return a.SessionTTL
	}
	return DefaultSessionTTL
}

func (a *Authenticator) lastSeenRefresh() time.Duration {
	if a.LastSeenRefresh > 0 {
		return a.LastSeenRefresh
	}
	return DefaultLastSeenRefresh
}

// normalizeGroups 让「无组」稳定编码为 [] 而不是 null（JSON 与 SQL 都更友好）。
func normalizeGroups(groups []domain.GroupID) []domain.GroupID {
	if groups == nil {
		return []domain.GroupID{}
	}
	return groups
}
