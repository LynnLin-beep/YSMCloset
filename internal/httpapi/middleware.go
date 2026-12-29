package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxPrincipal
)

// requestIDFrom 读出中间件生成的 requestId（用于错误体与日志关联）。
func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxRequestID).(string)
	return id
}

// principalFrom 读出认证中间件构造的主体。
func principalFrom(ctx context.Context) (*domain.Principal, bool) {
	p, ok := ctx.Value(ctxPrincipal).(*domain.Principal)
	return p, ok && p != nil
}

// newRequestID 生成 16 字节随机 requestId。客户端提供的同名头不被信任（防日志注入）。
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("t-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// requestID 是中间件链最外层：为每个请求生成 requestId 并回写到响应头。
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxRequestID, id)))
	})
}

// statusWriter 记录是否已经发出响应头，供 recover 判断还能不能写错误响应。
type statusWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *statusWriter) WriteHeader(status int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recoverMiddleware 兜住 panic：不向客户端泄漏栈或 panic 文本。
// 已被写过响应头时无法改状态码，只结束本次请求。
func recoverMiddleware(cfg Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := &statusWriter{ResponseWriter: w}
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				cfg.Logf("httpapi: panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				if sw.wrote {
					return
				}
				writeJSON(sw, http.StatusInternalServerError, errorBody{
					Code:      codeInternal,
					Message:   msgInternal,
					RequestID: requestIDFrom(r.Context()),
				})
			}()
			next.ServeHTTP(sw, r)
		})
	}
}

// headerWriter 在响应头发出前补上依赖 Content-Type 的安全头（HTML 才加 CSP）。
type headerWriter struct {
	http.ResponseWriter
	cfg         Config
	wroteHeader bool
}

func (w *headerWriter) apply() {
	h := w.Header()
	if ct := h.Get("Content-Type"); ct != "" && strings.HasPrefix(strings.ToLower(ct), "text/html") {
		h.Set("Content-Security-Policy", w.cfg.CSP)
	}
}

func (w *headerWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.apply()
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *headerWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.apply()
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

func (w *headerWriter) Flush() {
	if !w.wroteHeader {
		w.apply()
		w.wroteHeader = true
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *headerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// securityHeaders 集中设置安全响应头。
//
// Cache-Control: private, no-store 是硬要求（设计稿 §4.2：禁用公共缓存，防止
// 不可见资产经代理缓存泄漏）；HTML 响应额外加收紧的 CSP；所有响应都加 nosniff。
func securityHeaders(cfg Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Cache-Control", "private, no-store")
			h.Set("Pragma", "no-cache")
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Cross-Origin-Resource-Policy", "same-origin")
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			next.ServeHTTP(&headerWriter{ResponseWriter: w, cfg: cfg}, r)
		})
	}
}

// authMiddleware 用 Cookie 换取主体。解析失败不在这里报错：
// 未认证由各处理器显式返回 401，避免公共路由（登录）被拦。
func (s *server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := sessionToken(r, s.cfg.CookieName)
		if token == "" {
			next.ServeHTTP(w, r)
			return
		}
		p, err := s.svc.Principal(r.Context(), token)
		if err != nil || p == nil || !p.Active {
			next.ServeHTTP(w, r)
			return
		}
		s.ensureCSRFCookie(w, r)
		ctx := context.WithValue(r.Context(), ctxPrincipal, p)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// principal 取出主体，缺失时直接写 401 并返回 false。
func (s *server) principal(w http.ResponseWriter, r *http.Request) (*domain.Principal, bool) {
	p, ok := principalFrom(r.Context())
	if !ok {
		s.fail(w, r, domain.ErrUnauthorized)
		return nil, false
	}
	return p, true
}

// requireSession 是包装 handler 的认证守卫，供路由表声明「需要会话」。
func (s *server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := principalFrom(r.Context()); !ok {
			s.fail(w, r, domain.ErrUnauthorized)
			return
		}
		next(w, r)
	}
}

// sessionToken 读出会话 Cookie 明文。
func sessionToken(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil || c == nil {
		return ""
	}
	return c.Value
}

// newOpaqueToken 生成 32 字节 base64url（CSRF 双提交值）。
func newOpaqueToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// ensureCSRFCookie 在已认证请求上补发 CSRF Cookie（供前端双提交）。
func (s *server) ensureCSRFCookie(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.cfg.CSRFCookieName); err == nil && c != nil && c.Value != "" {
		return
	}
	token := newOpaqueToken()
	if token == "" {
		return
	}
	s.setCSRFCookie(w, token)
}

func (s *server) setCSRFCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.cfg.CSRFCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: false, // 同源脚本需要读取后放进 X-CSRF-Token
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cfg.CookieSecure,
	})
}

// csrfGuard 校验写请求的 CSRF：X-CSRF-Token 必须与双提交 Cookie 一致（常量时间比较），
// 且 Origin（若存在）必须同源或落在白名单内。
func (s *server) csrfGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isWriteMethod(r.Method) {
			next(w, r)
			return
		}
		if !s.originAllowed(r) {
			s.fail(w, r, domain.ErrForbidden)
			return
		}
		if !s.csrfTokenValid(r) {
			s.fail(w, r, domain.ErrForbidden)
			return
		}
		next(w, r)
	}
}

// csrfTokenValid 做双提交校验：缺头、缺 Cookie 或不等都失败。
func (s *server) csrfTokenValid(r *http.Request) bool {
	header := r.Header.Get("X-CSRF-Token")
	if header == "" {
		return false
	}
	c, err := r.Cookie(s.cfg.CSRFCookieName)
	if err != nil || c == nil || c.Value == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(header), []byte(c.Value)) == 1
}

// originAllowed 校验写请求 Origin：不存在时（curl/服务端客户端）放行，
// 存在时必须同源或命中白名单；Sec-Fetch-Site 显式 cross-site 一律拒绝。
func (s *server) originAllowed(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	raw := strings.TrimSpace(r.Header.Get("Origin"))
	if raw == "" {
		return true
	}
	if raw == "null" {
		return false
	}
	for _, allowed := range s.cfg.AllowedOrigins {
		if strings.EqualFold(allowed, raw) {
			return true
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// isWriteMethod 报告是否需要 CSRF 校验。
func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// loginHost 取远端主机（去掉端口）；解析不出端口时原样返回。
func loginHost(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return remoteAddr
}

// loginKey 是登录限速第一层的桶键：用户名 + 远端主机（去掉端口）。
func loginKey(username, remoteAddr string) string {
	return strings.ToLower(username) + "|" + loginHost(remoteAddr)
}

// rateLimiter 是按 key 的令牌桶，用于登录限速（防用户枚举与口令爆破）。
type rateLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	now     func() time.Time
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter 构造限速器；capacity 为桶容量（突发次数）。
func newRateLimiter(ratePerSecond float64, capacity int, now func() time.Time) *rateLimiter {
	if ratePerSecond <= 0 {
		ratePerSecond = defaultLoginRate
	}
	if capacity <= 0 {
		capacity = defaultLoginBurst
	}
	if now == nil {
		now = time.Now
	}
	return &rateLimiter{
		rate:    ratePerSecond,
		burst:   float64(capacity),
		now:     now,
		buckets: make(map[string]*tokenBucket),
	}
}

// allow 消耗一个令牌；桶空则拒绝。桶数量有硬上限，避免内存被任意键撑爆。
func (l *rateLimiter) allow(key string) bool {
	const maxBuckets = 4096

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxBuckets {
			l.evictLocked(now)
		}
		// evict 可能一个都清不掉（桶都还新）。此时**拒绝新键**而不是继续增长：
		// 上界是硬性的，内存不会被"键由调用方决定"撑爆。
		//
		// 这条路走不到对正常用户的影响：能填满 4096 个键的登录尝试，必然先被
		// 按来源的那一层（loginIPLimiter，12 次/分钟）挡住。
		if len(l.buckets) >= maxBuckets {
			return false
		}
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// evictLocked 清掉已经回满的桶（不再携带限速状态）。
func (l *rateLimiter) evictLocked(now time.Time) {
	for k, b := range l.buckets {
		if now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}
