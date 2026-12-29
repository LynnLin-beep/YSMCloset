// Package httpapi 是 YSMCloset 的 HTTP 接口层：REST / SSE 路由、认证与 CSRF 中间件、
// DTO 归一与错误映射。路由与 api/openapi.yaml 逐条对齐（见 routes_test.go）。
//
// 边界（与冻结契约一致）：
//   - 权限判定只在 app.Service 内完成；本包不做可见性判断，只负责把
//     domain 哨兵错误映射为对外状态码，且不可见与不存在都映射为 404。
//   - 内部错误文本永不下发给客户端；422 的 details 只来自 domain.ValidationError。
//   - 主体只来自认证中间件（Cookie），不接受请求体声明的身份。
package httpapi

import (
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
)

const (
	// defaultBasePath 与 OpenAPI servers[0].url 对齐。
	defaultBasePath = "/api/v1"
	// defaultCookieName 是会话 Cookie 名（OpenAPI securitySchemes.sessionCookie.name）。
	defaultCookieName = "ysmcloset_session"
	// defaultCSRFCookieName 是双提交 Cookie 名；非 HttpOnly，供同源脚本读取后放进 X-CSRF-Token。
	defaultCSRFCookieName = "ysmcloset_csrf"
	// defaultMaxBodyBytes 是请求体上限 1 MiB（计划 Global Constraints）。
	defaultMaxBodyBytes = 1 << 20
	// defaultLoginRate / defaultLoginBurst 是第一层登录限速默认值（按用户名 + 远端分桶）。
	defaultLoginRate  = 1.0
	defaultLoginBurst = 5
	// defaultLoginIPRate / defaultLoginIPBurst 是第二层的默认值（**只按远端地址**分桶）：
	// 12 次/分钟、突发 10 次。
	//
	// 为什么需要第二层：第一层的桶键含攻击者可控的用户名，换一个用户名就得到一个满桶，
	// 单 IP 可以用随机用户名无限尝试；而每次尝试都要付一次完整 Argon2id
	// （t=3、m=64 MiB、p=2），未认证即可打满内存与 CPU（见 auth.go 的 login）。
	// 这一层的键不可控，轮换用户名会立刻撞墙。
	//
	// 为什么比第一层宽：它限的是"同一个来源换账号"，不是"同一个账号被爆破"。
	// 太严会让 NAT 后共用出口的多个人互相挡；12/min 对真人登录仍宽松。
	defaultLoginIPRate  = 0.2
	defaultLoginIPBurst = 10
	// defaultSSEHeartbeat 是 SSE 心跳与重新授权间隔。
	defaultSSEHeartbeat = 15 * time.Second
	// defaultRetryHint 是 SSE 断线重连提示（毫秒）。
	defaultRetryHint = 3000
)

// DefaultCSP 是收紧的内容安全策略：不放行任意外部来源，模型声明的远程 URL 无法加载。
// 供 API HTML 响应与 SPA 静态前端共用，保持唯一真源。
const DefaultCSP = "default-src 'none'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self'; " +
	"media-src 'self' blob:; " +
	"connect-src 'self'; " +
	"worker-src 'self' blob:; " +
	"object-src 'none'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'none'"

// Config 是 HTTP 层的运行配置。零值可用（各字段有安全默认值）。
type Config struct {
	// BasePath 是 API 前缀，默认 "/api/v1"（须与 OpenAPI servers 对齐）。
	BasePath string
	// CookieName 是会话 Cookie 名，默认 "ysmcloset_session"。
	CookieName string
	// CSRFCookieName 是双提交 Cookie 名，默认 "ysmcloset_csrf"。
	CSRFCookieName string
	// CookieSecure 让会话与 CSRF Cookie 带 Secure；生产 HTTPS 必须开启，
	// 仅 loopback 明文模式可关闭（设计稿 §4.2）。
	CookieSecure bool
	// AllowedOrigins 是额外信任的写请求 Origin（同机 HTTPS 反代场景）。
	// 同源（Origin 的 host 等于请求 Host）始终允许；为空表示只允许同源。
	AllowedOrigins []string
	// MaxBodyBytes 是请求体上限，默认 1 MiB；超出返回 413。
	MaxBodyBytes int64
	// LoginRatePerSecond / LoginBurst 是第一层登录令牌桶参数（按用户名 + 远端分桶）。
	LoginRatePerSecond float64
	LoginBurst         int
	// LoginIPRatePerSecond / LoginIPBurst 是第二层登录令牌桶参数（只按远端地址分桶）。
	//
	// 这一层的键**不含任何请求内容**，因此不受"换用户名/换大小写"影响；它是
	// Argon2id 放大的第一道闸（见 auth.go 的 login 与 defaultLoginIPRate 的注释）。
	LoginIPRatePerSecond float64
	LoginIPBurst         int
	// SSEHeartbeat 是 SSE 心跳间隔，同时也是重新授权的检查间隔。
	SSEHeartbeat time.Duration
	// CSP 覆盖默认内容安全策略（只影响 HTML 响应）。
	CSP string
	// Now 是可注入时钟；测试不得直接依赖 time.Now。
	Now func() time.Time
	// Logf 是内部日志出口（不回显给客户端）。默认丢弃。
	Logf func(format string, args ...any)
	// Classifier 是可选的内置 AI 分类器；为 nil 或未配置 Provider 时，
	// POST /models/{id}/classify 返回 503 AI_NOT_CONFIGURED。
	Classifier *classifier.Service
}

// withDefaults 返回填好默认值的配置副本。
func (c Config) withDefaults() Config {
	if c.BasePath == "" {
		c.BasePath = defaultBasePath
	}
	for len(c.BasePath) > 1 && c.BasePath[len(c.BasePath)-1] == '/' {
		c.BasePath = c.BasePath[:len(c.BasePath)-1]
	}
	if c.BasePath[0] != '/' {
		c.BasePath = "/" + c.BasePath
	}
	if c.CookieName == "" {
		c.CookieName = defaultCookieName
	}
	if c.CSRFCookieName == "" {
		c.CSRFCookieName = defaultCSRFCookieName
	}
	if c.MaxBodyBytes <= 0 {
		c.MaxBodyBytes = defaultMaxBodyBytes
	}
	if c.LoginRatePerSecond <= 0 {
		c.LoginRatePerSecond = defaultLoginRate
	}
	if c.LoginBurst <= 0 {
		c.LoginBurst = defaultLoginBurst
	}
	if c.LoginIPRatePerSecond <= 0 {
		c.LoginIPRatePerSecond = defaultLoginIPRate
	}
	if c.LoginIPBurst <= 0 {
		c.LoginIPBurst = defaultLoginIPBurst
	}
	if c.SSEHeartbeat <= 0 {
		c.SSEHeartbeat = defaultSSEHeartbeat
	}
	if c.CSP == "" {
		c.CSP = DefaultCSP
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c
}

// now 返回当前时间（配置注入优先）。
func (c Config) now() time.Time { return c.Now() }
