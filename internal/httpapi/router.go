package httpapi

import (
	"net/http"
)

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
//
// 契约缺口（不在此处补路由，避免漂移；需 lead 走 "contract:" 变更）：
//   - app.Service.RenameTag / MergeTags 没有任何 OpenAPI 路由可挂载；
//   - app.Service.Suggest 没有 limit 参数，GET /tags/suggest 的 limit 只做区间校验；
//   - domain.ReviewItem 没有版本字段，PATCH /admin/reviews/{rev} 的 If-Match 只能由
//     客户端按 "r-<revisionId>-<version>" 构造（服务端无法在 GET 时回写该 ETag）。
var routeSpecs = []routeSpec{
	{method: http.MethodPost, path: "/sessions", public: true, csrfExempt: true, bind: func(s *server) http.HandlerFunc { return s.login }},
	{method: http.MethodDelete, path: "/sessions/current", bind: func(s *server) http.HandlerFunc { return s.logout }},
	{method: http.MethodGet, path: "/me", bind: func(s *server) http.HandlerFunc { return s.me }},

	{method: http.MethodGet, path: "/models", bind: func(s *server) http.HandlerFunc { return s.searchModels }},
	{method: http.MethodGet, path: "/tags/suggest", bind: func(s *server) http.HandlerFunc { return s.suggestTags }},
	{method: http.MethodGet, path: "/models/{id}", bind: func(s *server) http.HandlerFunc { return s.modelDetail }},
	{method: http.MethodPatch, path: "/models/{id}", bind: func(s *server) http.HandlerFunc { return s.patchModel }},
	{method: http.MethodGet, path: "/models/{id}/versions", bind: func(s *server) http.HandlerFunc { return s.modelVersions }},
	{method: http.MethodGet, path: "/models/{id}/package", bind: func(s *server) http.HandlerFunc { return s.downloadPackage }},
	{method: http.MethodPost, path: "/models/{id}/classify", bind: func(s *server) http.HandlerFunc { return s.classifyModel }},
	{method: http.MethodPost, path: "/models/bulk-tag", bind: func(s *server) http.HandlerFunc { return s.bulkTag }},
	{method: http.MethodGet, path: "/models/{id}/revisions/{rev}/preview", bind: func(s *server) http.HandlerFunc { return s.preview }},
	{method: http.MethodGet, path: "/models/{id}/revisions/{rev}/resources/{rid}", bind: func(s *server) http.HandlerFunc { return s.previewResource }},

	{method: http.MethodGet, path: "/admin/reviews", bind: func(s *server) http.HandlerFunc { return s.reviews }},
	{method: http.MethodPatch, path: "/admin/reviews/{rev}", bind: func(s *server) http.HandlerFunc { return s.decideReview }},
	{method: http.MethodGet, path: "/admin/reviews/{rev}/preview", bind: func(s *server) http.HandlerFunc { return s.reviewPreview }},
	{method: http.MethodGet, path: "/admin/reviews/{rev}/resources/{rid}", bind: func(s *server) http.HandlerFunc { return s.reviewResource }},

	{method: http.MethodGet, path: "/admin/roots", bind: func(s *server) http.HandlerFunc { return s.roots }},
	{method: http.MethodPost, path: "/admin/roots", bind: func(s *server) http.HandlerFunc { return s.createRoot }},
	{method: http.MethodPatch, path: "/admin/roots/{id}", bind: func(s *server) http.HandlerFunc { return s.patchRoot }},
	{method: http.MethodPost, path: "/admin/roots/{id}/filename-sync", bind: func(s *server) http.HandlerFunc { return s.filenameSync }},
	{method: http.MethodPost, path: "/admin/roots/{id}/scans", bind: func(s *server) http.HandlerFunc { return s.requestScan }},
	{method: http.MethodGet, path: "/admin/jobs/{id}", bind: func(s *server) http.HandlerFunc { return s.jobStatus }},
	{method: http.MethodGet, path: "/admin/jobs/{id}/events", bind: func(s *server) http.HandlerFunc { return s.jobEvents }},

	{method: http.MethodGet, path: "/admin/users", bind: func(s *server) http.HandlerFunc { return s.users }},
	{method: http.MethodPost, path: "/admin/users", bind: func(s *server) http.HandlerFunc { return s.createUser }},
	{method: http.MethodPatch, path: "/admin/users/{id}", bind: func(s *server) http.HandlerFunc { return s.updateUser }},

	{method: http.MethodGet, path: "/admin/groups", bind: func(s *server) http.HandlerFunc { return s.groups }},
	{method: http.MethodPost, path: "/admin/groups", bind: func(s *server) http.HandlerFunc { return s.createGroup }},
	{method: http.MethodGet, path: "/admin/groups/{id}/members", bind: func(s *server) http.HandlerFunc { return s.groupMembers }},
	{method: http.MethodPut, path: "/admin/groups/{id}/members", bind: func(s *server) http.HandlerFunc { return s.setGroupMembers }},

	// 模型组（同一模型的多个版本）与上面的 ACL 用户组是两种资源，因此另立路径段。
	{method: http.MethodGet, path: "/admin/model-groups", bind: func(s *server) http.HandlerFunc { return s.listModelGroups }},
	{method: http.MethodPatch, path: "/admin/model-groups/{id}", bind: func(s *server) http.HandlerFunc { return s.renameModelGroup }},
	{method: http.MethodPost, path: "/admin/model-groups/{id}/members", bind: func(s *server) http.HandlerFunc { return s.mergeModelGroup }},
	{method: http.MethodPost, path: "/admin/model-groups/{id}/split", bind: func(s *server) http.HandlerFunc { return s.splitModelGroup }},

	{method: http.MethodGet, path: "/admin/tags", bind: func(s *server) http.HandlerFunc { return s.tags }},
	{method: http.MethodPost, path: "/admin/tags", bind: func(s *server) http.HandlerFunc { return s.createTag }},
	{method: http.MethodPatch, path: "/admin/tags/{id}", bind: func(s *server) http.HandlerFunc { return s.renameTag }},
	{method: http.MethodPost, path: "/admin/tags/merge", bind: func(s *server) http.HandlerFunc { return s.mergeTags }},

	{method: http.MethodGet, path: "/admin/tag-policies", bind: func(s *server) http.HandlerFunc { return s.policies }},
	{method: http.MethodGet, path: "/admin/tag-policies/{tagId}", bind: func(s *server) http.HandlerFunc { return s.policyImpact }},
	{method: http.MethodPut, path: "/admin/tag-policies/{tagId}", bind: func(s *server) http.HandlerFunc { return s.setPolicy }},

	{method: http.MethodGet, path: "/admin/audit", bind: func(s *server) http.HandlerFunc { return s.audit }},
	{method: http.MethodGet, path: "/admin/bindings", bind: func(s *server) http.HandlerFunc { return s.bindings }},
	{method: http.MethodPost, path: "/admin/bindings", bind: func(s *server) http.HandlerFunc { return s.createBinding }},
	{method: http.MethodDelete, path: "/admin/bindings/{id}", bind: func(s *server) http.HandlerFunc { return s.revokeBinding }},
}

// Routes 返回与 OpenAPI 对齐的路由清单（供契约漂移测试与 CI 使用）。
func Routes() []Route {
	out := make([]Route, 0, len(routeSpecs))
	for _, spec := range routeSpecs {
		out = append(out, Route{Method: spec.method, Path: spec.path})
	}
	return out
}

// fallbackMethods 是需要显式兜底 405 的方法集合。
// 逐方法注册（而不是注册一条「无方法」的路径模式）是必须的：
// 路径模式 "…/models/{id}" 会与同层的字面路径 "…/models/bulk-tag" 冲突，
// ServeMux 会因此 panic，而方法+路径模式之间只有更具体的字面路径胜出，不冲突。
var fallbackMethods = []string{
	http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
}

// mux 注册全部路由。使用 Go 1.22+ ServeMux 的方法 + 路径通配语法，不引第三方 router。
//
// 额外注册两类兜底，保证错误体仍是统一的 JSON（而不是 mux 的纯文本）：
//   - 已知路径上未声明的方法 → 405 METHOD_NOT_ALLOWED
//   - 根模式 "/" → 404 NOT_FOUND
func (s *server) mux() *http.ServeMux {
	mux := http.NewServeMux()

	declared := make(map[string]map[string]bool, len(routeSpecs))
	registered := make(map[string]bool, len(routeSpecs))
	for _, spec := range routeSpecs {
		pattern := spec.method + " " + s.cfg.BasePath + spec.path
		if registered[pattern] {
			continue // 同一操作只注册一次（防御性，不改行为）
		}
		registered[pattern] = true

		h := spec.bind(s)
		// 写请求先过 CSRF，但「需要会话」包在最外层：未认证一律先得到 401，
		// 已认证但 CSRF 不合法才得到 403（与计划里的中间件顺序一致）。
		if isWriteMethod(spec.method) && !spec.csrfExempt {
			h = s.csrfGuard(h)
		}
		if !spec.public {
			h = s.requireSession(h)
		}
		mux.Handle(pattern, h)

		if declared[spec.path] == nil {
			declared[spec.path] = make(map[string]bool, 2)
		}
		declared[spec.path][spec.method] = true
	}

	for path, methods := range declared {
		for _, method := range fallbackMethods {
			if methods[method] {
				continue
			}
			mux.Handle(method+" "+s.cfg.BasePath+path, http.HandlerFunc(s.methodNotAllowed))
		}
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
