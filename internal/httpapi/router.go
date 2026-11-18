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

// Route 是路由表的一条记录（路径相对 API 前缀，与 OpenAPI paths 同形）。
type Route struct {
	Method string
	Path   string
}

// routeSpec 是内部路由描述：绑定的处理器与「是否需要会话 / 是否有 CSRF token 可校验」。
type routeSpec struct {
	method string
	path   string
	// public 为 true 时不要求会话（仅登录）。
	public bool
	// csrfExempt 为 true 时跳过 CSRF token 校验（登录时尚无会话，只能校验 Origin）。
	csrfExempt bool
	bind       func(*server) http.HandlerFunc
}

// routeSpecs 是与 api/openapi.yaml 逐条对齐的唯一路由清单。
// 顺序与 OpenAPI 文档顺序一致；routes_test.go 会用 yaml 解析契约后比对集合。
var routeSpecs = []routeSpec{
	{method: http.MethodPost, path: "/sessions", public: true, csrfExempt: true, bind: func(s *server) http.HandlerFunc { return s.login }},
	{method: http.MethodDelete, path: "/sessions/current", bind: func(s *server) http.HandlerFunc { return s.logout }},
	{method: http.MethodGet, path: "/me", bind: func(s *server) http.HandlerFunc { return s.me }},

	{method: http.MethodGet, path: "/models", bind: func(s *server) http.HandlerFunc { return s.searchModels }},
	{method: http.MethodGet, path: "/tags/suggest", bind: func(s *server) http.HandlerFunc { return s.suggestTags }},
	{method: http.MethodGet, path: "/models/{id}", bind: func(s *server) http.HandlerFunc { return s.modelDetail }},
	{method: http.MethodPatch, path: "/models/{id}", bind: func(s *server) http.HandlerFunc { return s.patchModel }},
	{method: http.MethodPost, path: "/models/bulk-tag", bind: func(s *server) http.HandlerFunc { return s.bulkTag }},
	{method: http.MethodGet, path: "/models/{id}/revisions/{rev}/preview", bind: func(s *server) http.HandlerFunc { return s.preview }},
	{method: http.MethodGet, path: "/models/{id}/revisions/{rev}/resources/{rid}", bind: func(s *server) http.HandlerFunc { return s.previewResource }},

	{method: http.MethodGet, path: "/admin/reviews", bind: func(s *server) http.HandlerFunc { return s.reviews }},
	{method: http.MethodPatch, path: "/admin/reviews/{rev}", bind: func(s *server) http.HandlerFunc { return s.decideReview }},
	{method: http.MethodGet, path: "/admin/reviews/{rev}/preview", bind: func(s *server) http.HandlerFunc { return s.reviewPreview }},

	{method: http.MethodGet, path: "/admin/roots", bind: func(s *server) http.HandlerFunc { return s.roots }},
	{method: http.MethodPost, path: "/admin/roots", bind: func(s *server) http.HandlerFunc { return s.createRoot }},
	{method: http.MethodPost, path: "/admin/roots/{id}/scans", bind: func(s *server) http.HandlerFunc { return s.requestScan }},
	{method: http.MethodGet, path: "/admin/jobs/{id}", bind: func(s *server) http.HandlerFunc { return s.jobStatus }},
	{method: http.MethodGet, path: "/admin/jobs/{id}/events", bind: func(s *server) http.HandlerFunc { return s.jobEvents }},

	{method: http.MethodGet, path: "/admin/users", bind: func(s *server) http.HandlerFunc { return s.users }},
	{method: http.MethodPost, path: "/admin/users", bind: func(s *server) http.HandlerFunc { return s.createUser }},
	{method: http.MethodPatch, path: "/admin/users/{id}", bind: func(s *server) http.HandlerFunc { return s.updateUser }},

	{method: http.MethodGet, path: "/admin/groups", bind: func(s *server) http.HandlerFunc { return s.groups }},
	{method: http.MethodPost, path: "/admin/groups", bind: func(s *server) http.HandlerFunc { return s.createGroup }},
	{method: http.MethodPut, path: "/admin/groups/{id}/members", bind: func(s *server) http.HandlerFunc { return s.setGroupMembers }},

	{method: http.MethodGet, path: "/admin/tags", bind: func(s *server) http.HandlerFunc { return s.tags }},
	{method: http.MethodPost, path: "/admin/tags", bind: func(s *server) http.HandlerFunc { return s.createTag }},

	{method: http.MethodGet, path: "/admin/tag-policies", bind: func(s *server) http.HandlerFunc { return s.policies }},
	{method: http.MethodGet, path: "/admin/tag-policies/{tagId}", bind: func(s *server) http.HandlerFunc { return s.policyImpact }},
	{method: http.MethodPut, path: "/admin/tag-policies/{tagId}", bind: func(s *server) http.HandlerFunc { return s.setPolicy }},

	{method: http.MethodGet, path: "/admin/audit", bind: func(s *server) http.HandlerFunc { return s.audit }},
}

// Routes 返回与 OpenAPI 对齐的路由清单（供契约漂移测试与 CI 使用）。
func Routes() []Route {
	out := make([]Route, 0, len(routeSpecs))
	for _, spec := range routeSpecs {
		out = append(out, Route{Method: spec.method, Path: spec.path})
	}
	return out
}

// mux 注册全部路由。使用 Go 1.22+ ServeMux 的方法 + 路径通配语法，不引第三方 router。
//
// 额外注册两类兜底，保证错误体仍是统一的 JSON（而不是 mux 的纯文本）：
//   - 每个已知路径的「无方法」模式 → 405 METHOD_NOT_ALLOWED
//   - 根模式 "/" → 404 NOT_FOUND
func (s *server) mux() *http.ServeMux {
	mux := http.NewServeMux()

	pathOnly := make(map[string]bool, len(routeSpecs))
	registered := make(map[string]bool, len(routeSpecs))
	for _, spec := range routeSpecs {
		pattern := spec.method + " " + s.cfg.BasePath + spec.path
		if registered[pattern] {
			continue // 同一操作只注册一次（防御性，不改行为）
		}
		registered[pattern] = true

		h := spec.bind(s)
		if !spec.public {
			h = s.requireSession(h)
		}
		if isWriteMethod(spec.method) && !spec.csrfExempt {
			h = s.csrfGuard(h)
		}
		mux.Handle(pattern, h)
		pathOnly[spec.path] = true
	}

	for path := range pathOnly {
		mux.Handle(s.cfg.BasePath+path, http.HandlerFunc(s.methodNotAllowed))
	}
	mux.Handle("/", http.HandlerFunc(s.notFound))
	return mux
}

// methodNotAllowed 让「路径存在但方法不支持」返回统一 JSON 405。
func (s *server) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusMethodNotAllowed, errorBody{
		Code:      codeMethodNotAllowed,
		Message:   msgMethodNotAllowed,
		RequestID: requestIDFrom(r.Context()),
	})
}

// notFound 让未注册路径返回统一 JSON 404（不暴露路由表细节）。
func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, errorBody{
		Code:      codeNotFound,
		Message:   msgNotFound,
		RequestID: requestIDFrom(r.Context()),
	})
}
