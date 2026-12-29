package app

import (
	"context"
	"fmt"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Login 校验凭据并签发会话。失败统一 domain.ErrUnauthorized（不区分用户不存在/口令错误/禁用）。
func (a *App) Login(ctx context.Context, username, password string) (*LoginResult, error) {
	res, err := a.auth.Authenticate(ctx, username, password)
	if err != nil {
		return nil, err
	}
	// 登录成功写审计；审计失败不回滚已签发的会话，但必须记录到日志。
	actErr := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		return a.audit(ctx, tx, res.Principal, "auth.login", "session", res.Principal.Username, "")
	})
	if actErr != nil {
		a.log.ErrorContext(ctx, "audit login failed", "err", actErr, "user", res.Principal.Username)
	}
	return res, nil
}

// Logout 注销当前会话（幂等）。
func (a *App) Logout(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	p, err := a.auth.Principal(ctx, token)
	if err != nil {
		return nil // 令牌已失效：注销视为成功
	}
	if err := a.auth.Logout(ctx, token); err != nil {
		return err
	}
	actErr := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		return a.audit(ctx, tx, *p, "auth.logout", "session", p.Username, "")
	})
	if actErr != nil {
		a.log.ErrorContext(ctx, "audit logout failed", "err", actErr)
	}
	return nil
}

// Principal 用明文令牌换取主体（认证中间件调用）。
func (a *App) Principal(ctx context.Context, token string) (*domain.Principal, error) {
	return a.auth.Principal(ctx, token)
}

// Account 返回 /me 的主体信息。
func (a *App) Account(ctx context.Context, p domain.Principal) (*Account, error) {
	var out Account
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		u, err := tx.Identities().UserByID(ctx, p.UserID)
		if err != nil {
			return err
		}
		if !u.Active {
			return domain.ErrUnauthorized
		}
		groups, err := tx.Identities().GroupsOfUser(ctx, p.UserID)
		if err != nil {
			return err
		}
		policyEpoch, _, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		out = Account{
			User:        userView{ID: u.ID, Username: u.Username, Role: u.Role, Active: u.Active},
			PolicyEpoch: policyEpoch,
			Groups:      make([]groupView, 0, len(groups)),
		}
		for _, gid := range groups {
			g, err := tx.Identities().GroupByID(ctx, gid)
			if err != nil {
				return fmt.Errorf("load group %s: %w", gid, err)
			}
			out.Groups = append(out.Groups, groupView{ID: g.ID, Name: g.Name})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
