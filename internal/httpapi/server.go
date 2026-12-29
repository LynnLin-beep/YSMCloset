package httpapi

import (
	"net/http"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
)

// server 持有依赖与配置；所有处理器都是它的方法。
type server struct {
	svc app.Service
	cfg Config
	// loginLimiter 是第二层：键 = 用户名 + 远端（防同一账号被爆破）。
	loginLimiter *rateLimiter
	// loginIPLimiter 是限制"同一来源换账号"的那一层：键**只**有远端地址。
	//
	// 两层必须都在：只有第一层时，桶键里的用户名由请求方决定，换一个就得到满桶，
	// 单 IP 可用随机用户名无限调用登录（每次都付 Argon2id）。
	loginIPLimiter *rateLimiter
}

// New 构造 HTTP 处理器。中间件顺序：
//
//	requestID → recover（不泄漏栈）→ 安全头（private/no-store、nosniff、HTML 的 CSP）
//	→ 认证（Cookie → app.Service.Principal）→ 路由（写请求再经 CSRF，登录再经限速）
//
// 顺序即安全边界：认证先于 CSRF（未认证请求先得到 401），CSRF 先于用例层。
func New(svc app.Service, cfg Config) http.Handler {
	cfg = cfg.withDefaults()
	s := &server{
		svc:            svc,
		cfg:            cfg,
		loginLimiter:   newRateLimiter(cfg.LoginRatePerSecond, cfg.LoginBurst, cfg.Now),
		loginIPLimiter: newRateLimiter(cfg.LoginIPRatePerSecond, cfg.LoginIPBurst, cfg.Now),
	}
	return requestID(recoverMiddleware(cfg)(securityHeaders(cfg)(s.authMiddleware(s.mux()))))
}
