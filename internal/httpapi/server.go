package httpapi

import (
	"net/http"

	"github.com/ysm-model-manager/ymm/internal/app"
)

// server 持有依赖与配置；所有处理器都是它的方法。
type server struct {
	svc          app.Service
	cfg          Config
	loginLimiter *rateLimiter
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
		svc:          svc,
		cfg:          cfg,
		loginLimiter: newRateLimiter(cfg.LoginRatePerSecond, cfg.LoginBurst, cfg.Now),
	}
	return requestID(recoverMiddleware(cfg)(securityHeaders(cfg)(s.authMiddleware(s.mux()))))
}
