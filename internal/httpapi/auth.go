package httpapi

import (
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// loginBody 是 POST /sessions 的请求体（additionalProperties: false）。
type loginBody struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// login 处理登录：Origin 校验 → 请求体校验 → 登录限速 → 认证 → 下发 HttpOnly Cookie。
//
// 令牌只经 Cookie 下发，绝不进响应体（设计稿 §4.2）。
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	// 登录时尚无会话令牌，无法做双提交；Origin 校验仍必须做（防登录 CSRF）。
	if !s.originAllowed(r) {
		s.fail(w, r, domain.ErrForbidden)
		return
	}
	var body loginBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validateLogin(body); err != nil {
		s.fail(w, r, err)
		return
	}
	// 两层限速，先按来源、再按账号：
	//
	//  1. loginIPLimiter：键只有远端地址，**不含任何请求内容**。它挡的是"同一来源换着
	//     用户名试"——第一层的桶键里用户名由请求方决定，换一个就得到一个满桶，单 IP
	//     可以用随机用户名无限调用；而每次调用都要付一次完整 Argon2id
	//     （t=3、m=64 MiB、p=2），未认证即可打满内存与 CPU。
	//  2. loginLimiter：键 =「用户名 + 远端」，挡"同一账号被反复爆破"，
	//     且不同远端之间互不影响。
	//
	// 顺序不能反：先过不可控的那一层，攻击者连制造桶的机会都没有。
	if !s.loginIPLimiter.allow(loginHost(r.RemoteAddr)) {
		s.fail(w, r, domain.ErrRateLimited)
		return
	}
	if !s.loginLimiter.allow(loginKey(body.Username, r.RemoteAddr)) {
		s.fail(w, r, domain.ErrRateLimited)
		return
	}

	res, err := s.svc.Login(r.Context(), body.Username, body.Password)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res == nil || res.Token == "" {
		s.fail(w, r, domain.ErrUnauthorized)
		return
	}

	// 先取账户视图，再落 Cookie：若读取失败则立即吊销刚签发的会话，避免留下孤儿会话。
	acct, err := s.svc.Account(r.Context(), res.Principal)
	if err != nil {
		_ = s.svc.Logout(r.Context(), res.Token)
		s.fail(w, r, err)
		return
	}

	s.setSessionCookie(w, res)
	csrf := newOpaqueToken()
	if csrf != "" {
		s.setCSRFCookie(w, csrf)
	}
	writeJSON(w, http.StatusOK, toAccount(acct))
}

// validateLogin 只做形状校验（长度），不判断凭据正确性。
func validateLogin(body loginBody) error {
	var fields []domain.FieldError
	if n := utf8.RuneCountInString(body.Username); n < 1 || n > 128 {
		fields = append(fields, domain.FieldError{Field: "username", Reason: "LENGTH"})
	}
	if n := utf8.RuneCountInString(body.Password); n < 1 || n > 512 {
		fields = append(fields, domain.FieldError{Field: "password", Reason: "LENGTH"})
	}
	if len(fields) > 0 {
		return invalidFields(fields...)
	}
	return nil
}

// setSessionCookie 下发会话 Cookie：HttpOnly / SameSite=Lax / Path=/，HTTPS 加 Secure。
func (s *server) setSessionCookie(w http.ResponseWriter, res *app.LoginResult) {
	c := &http.Cookie{
		Name:     s.cfg.CookieName,
		Value:    res.Token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	}
	if !res.ExpiresAt.IsZero() {
		c.Expires = res.ExpiresAt.UTC()
		if ttl := int(time.Until(res.ExpiresAt).Seconds()); ttl > 0 {
			c.MaxAge = ttl
		}
	}
	http.SetCookie(w, c)
}

// logout 注销当前会话：吊销服务端会话并清空 Cookie。
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	token := sessionToken(r, s.cfg.CookieName)
	if token == "" {
		s.fail(w, r, domain.ErrUnauthorized)
		return
	}
	if err := s.svc.Logout(r.Context(), token); err != nil {
		s.fail(w, r, err)
		return
	}
	s.clearCookies(w)
	writeNoContent(w)
}

// clearCookies 清空会话与 CSRF Cookie。
func (s *server) clearCookies(w http.ResponseWriter) {
	for _, name := range []string{s.cfg.CookieName, s.cfg.CSRFCookieName} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: name == s.cfg.CookieName,
			SameSite: http.SameSiteLaxMode,
			Secure:   s.cfg.CookieSecure,
			Expires:  time.Unix(0, 0).UTC(),
		})
	}
}

// me 返回当前主体、角色、组与策略代次。
func (s *server) me(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	acct, err := s.svc.Account(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toAccount(acct))
}
