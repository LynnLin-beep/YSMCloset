package httpapi

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 分页与检索参数上限（与 api/openapi.yaml 一致）。
const (
	defaultSearchLimit  = 24
	maxSearchLimit      = 100
	maxQueryLength      = 200
	maxSuggestLimit     = 50
	defaultSuggestLimit = 10
	maxSuggestPrefix    = 64
)

// previewIRMediaType 是 ModelIR v1 的固定媒体类型。
const previewIRMediaType = "application/vnd.ysmcloset.preview-ir+json"

// searchModels 处理 GET /models：关键词 + 五类分面 + 游标。
func (s *server) searchModels(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	req, err := parseSearchRequest(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.svc.Search(r.Context(), *p, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res == nil {
		res = &app.SearchResult{}
	}
	page := res.SearchResult
	writeJSON(w, http.StatusOK, normalizeSearchPage(&page))
}

// parseSearchRequest 把查询串解析为 app.SearchRequest，并做形状校验。
func parseSearchRequest(r *http.Request) (app.SearchRequest, error) {
	q := r.URL.Query()
	var req app.SearchRequest

	raw := strings.TrimSpace(q.Get("q"))
	if utf8.RuneCountInString(raw) > maxQueryLength {
		return req, invalid("q", "LENGTH")
	}
	limit, err := queryInt(q, "limit", defaultSearchLimit, 1, maxSearchLimit)
	if err != nil {
		return req, err
	}
	// `grouped` 默认 true（按组收敛）；只有显式 false 才逐版本返回。
	// 反向布尔进 app.SearchRequest.Ungrouped：零值 = 收敛，漏赋值不会 fail-open。
	grouped, err := queryBool(q, "grouped", true)
	if err != nil {
		return req, err
	}

	req.Query = raw
	req.Cursor = q.Get("cursor")
	req.Limit = limit
	req.Ungrouped = !grouped
	req.Filters = domain.Filters{
		Author:    tagIDs(q, "author"),
		Work:      tagIDs(q, "work"),
		Character: tagIDs(q, "character"),
		Rating:    tagIDs(q, "rating"),
		Custom:    tagIDs(q, "tag"),
	}
	return req, nil
}

// suggestTags 处理 GET /tags/suggest：前缀必填，类型可选。
func (s *server) suggestTags(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	prefix := strings.TrimSpace(q.Get("prefix"))
	if prefix == "" || utf8.RuneCountInString(prefix) > maxSuggestPrefix {
		s.fail(w, r, invalid("prefix", "LENGTH"))
		return
	}
	limit, err := queryInt(q, "limit", defaultSuggestLimit, 1, maxSuggestLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	types, err := tagTypes(q, "types")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, err := s.svc.Suggest(r.Context(), *p, prefix, types, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// modelDetail 处理 GET /models/{id}：不可见与不存在统一 404（由用例层给出）。
// 成功时回写强 ETag，供后续 PATCH 的 If-Match 使用。
func (s *server) modelDetail(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	detail, err := s.svc.ModelDetail(r.Context(), *p, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	detail = normalizeModelDetail(detail)
	w.Header().Set("ETag", formatETag(etagModel, string(detail.ID), detail.RowVersion))
	writeJSON(w, http.StatusOK, detail)
}

// patchBody 是可编辑普通字段（受控标签不在此处，见 OpenAPI PatchRequest）。
type patchBody struct {
	DisplayName *string        `json:"displayName,omitempty"`
	AddTags     []domain.TagID `json:"addTags,omitempty"`
	RemoveTags  []domain.TagID `json:"removeTags,omitempty"`
	// Notes 是版本备注（≤1000 字符）。指针三态：nil = 不改动、"" = 清空、有值 = 覆盖。
	//
	// 长度上限由用例层校验（SQLite 是 TEXT、MariaDB 是 VARCHAR(1000)，
	// 越界行为不同，只能有一处判定）；handler 只负责把三态原样透传。
	Notes *string `json:"notes,omitempty"`
}

// patchModel 处理 PATCH /models/{id}：If-Match 强校验 + 普通字段编辑。
func (s *server) patchModel(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	// If-Match 必须在读请求体之前校验：绝不「解析失败当作没传」而静默覆盖并发写入。
	expected, err := parseIfMatch(r.Header.Get("If-Match"), etagModel, string(id))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var body patchBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validatePatch(body); err != nil {
		s.fail(w, r, err)
		return
	}
	detail, err := s.svc.PatchModel(r.Context(), *p, id, expected, app.PatchRequest{
		DisplayName: body.DisplayName,
		AddTags:     body.AddTags,
		RemoveTags:  body.RemoveTags,
		Notes:       body.Notes,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	detail = normalizeModelDetail(detail)
	w.Header().Set("ETag", formatETag(etagModel, string(detail.ID), detail.RowVersion))
	writeJSON(w, http.StatusOK, detail)
}

// validatePatch 只校验形状（显示名长度），受控标签与权限由用例层判定。
func validatePatch(body patchBody) error {
	if body.DisplayName == nil {
		return nil
	}
	name := strings.TrimSpace(*body.DisplayName)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxQueryLength {
		return invalid("displayName", "LENGTH")
	}
	return nil
}

// bulkTagBody 是 POST /models/bulk-tag 的请求体。
type bulkTagBody struct {
	Items []struct {
		ModelID            domain.ModelID `json:"modelId"`
		ExpectedRowVersion int64          `json:"expectedRowVersion"`
	} `json:"items"`
	AddTags    []domain.TagID `json:"addTags,omitempty"`
	RemoveTags []domain.TagID `json:"removeTags,omitempty"`
}

// maxBulkTagItems 是批量打标的默认上限（计划 Global Constraints：100）。
const maxBulkTagItems = 100

// bulkTag 处理 POST /models/bulk-tag：整批原子，任一对象失败整批不生效（用例层保证）。
func (s *server) bulkTag(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body bulkTagBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := validateBulkTag(body); err != nil {
		s.fail(w, r, err)
		return
	}
	req := app.BulkTagRequest{
		Items:      make([]app.BulkTagItem, 0, len(body.Items)),
		AddTags:    body.AddTags,
		RemoveTags: body.RemoveTags,
	}
	for _, item := range body.Items {
		req.Items = append(req.Items, app.BulkTagItem{
			ModelID:            item.ModelID,
			ExpectedRowVersion: item.ExpectedRowVersion,
		})
	}
	res, err := s.svc.BulkTag(r.Context(), *p, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res == nil {
		res = &app.BulkTagResult{}
	}
	res.Updated = nonNil(res.Updated)
	writeJSON(w, http.StatusOK, res)
}

// validateBulkTag 校验批次的形状与上限（权限、受控标签、版本冲突由用例层判定）。
func validateBulkTag(body bulkTagBody) error {
	if len(body.Items) == 0 {
		return invalid("items", "REQUIRED")
	}
	if len(body.Items) > maxBulkTagItems {
		return invalid("items", "TOO_MANY")
	}
	var fields []domain.FieldError
	for i, item := range body.Items {
		if strings.TrimSpace(string(item.ModelID)) == "" {
			fields = append(fields, domain.FieldError{
				Field:  "items[" + strconv.Itoa(i) + "].modelId",
				Reason: "REQUIRED",
			})
		}
		if item.ExpectedRowVersion < 0 {
			fields = append(fields, domain.FieldError{
				Field:  "items[" + strconv.Itoa(i) + "].expectedRowVersion",
				Reason: "RANGE",
			})
		}
	}
	if len(fields) > 0 {
		return invalidFields(fields...)
	}
	return nil
}

// preview 处理 GET /models/{id}/revisions/{rev}/preview（普通库路由，adminRoute=false）。
func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	s.writePreview(w, r,
		domain.ModelID(r.PathValue("id")),
		domain.RevisionID(r.PathValue("rev")),
		false)
}

// writePreview 取已审 IR 并下发。IR 不含物理路径；空 IR 视为不可用（404）。
// id 允许为空：管理面审核预览只带版本 ID。
func (s *server) writePreview(w http.ResponseWriter, r *http.Request, id domain.ModelID, rev domain.RevisionID, adminRoute bool) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	if rev == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	bundle, err := s.svc.Preview(r.Context(), *p, id, rev, adminRoute)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if bundle == nil || len(bundle.IR) == 0 {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	w.Header().Set("Content-Type", previewIRMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(bundle.IR)
}

// previewResource 处理 GET /models/{id}/revisions/{rev}/resources/{rid}：
// 类型白名单（png/jpeg）+ 固定 Content-Type + nosniff。
func (s *server) previewResource(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	rev := domain.RevisionID(r.PathValue("rev"))
	artifactID := r.PathValue("rid")
	if id == "" || rev == "" || artifactID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	res, err := s.svc.PreviewResource(r.Context(), *p, id, rev, artifactID, false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res == nil || !isAllowedAssetMediaType(res.MediaType) {
		// 非白名单类型按不可见处理：不确认资源存在，也不以 SVG 等可执行类型下发。
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	if res.Open == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	data, err := res.Open()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", res.MediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// isAllowedAssetMediaType 是首版纹理白名单：仅 PNG 与 JPEG（计划 Global Constraints）。
func isAllowedAssetMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png", "image/jpeg":
		return true
	}
	return false
}

// queryInt 解析整数查询参数并做区间校验；缺省返回默认值。
func queryInt(q url.Values, name string, def, min, max int) (int, error) {
	raw := strings.TrimSpace(q.Get(name))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < min || v > max {
		return 0, invalid(name, "RANGE")
	}
	return v, nil
}

// queryBool 解析布尔查询参数；缺省返回默认值。
//
// 非法值一律 422 而不是回落默认值：`?grouped=false` 决定返回条数的语义
// （每组一条 vs 每版本一条），静默回落到默认会让脚本拿到与预期相反的结果，
// 而这正是本次发布里最容易被误读的一处（设计稿 §12）。
// 接受 strconv.ParseBool 的写法（true/false/1/0/t/f），覆盖脚本与前端两种来源。
func queryBool(q url.Values, name string, def bool) (bool, error) {
	raw := strings.TrimSpace(q.Get(name))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, invalid(name, "ENUM")
	}
	return v, nil
}

// tagIDs 解析可重复/逗号分隔的标签 ID 参数。
func tagIDs(q url.Values, name string) []domain.TagID {
	values := multiValues(q, name)
	if len(values) == 0 {
		return nil
	}
	out := make([]domain.TagID, 0, len(values))
	for _, v := range values {
		out = append(out, domain.TagID(v))
	}
	return out
}

// tagTypes 解析标签类型参数并校验枚举；空表示不限制。
func tagTypes(q url.Values, name string) ([]domain.TagType, error) {
	values := multiValues(q, name)
	if len(values) == 0 {
		return nil, nil
	}
	out := make([]domain.TagType, 0, len(values))
	var fields []domain.FieldError
	for _, v := range values {
		t := domain.TagType(v)
		if !t.Valid() {
			fields = append(fields, domain.FieldError{Field: name, Reason: "ENUM"})
			continue
		}
		out = append(out, t)
	}
	if len(fields) > 0 {
		return nil, invalidFields(fields...)
	}
	return out, nil
}

// multiValues 同时支持重复参数（?a=1&a=2）与逗号分隔（?a=1,2）。
func multiValues(q url.Values, name string) []string {
	raw := q[name]
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}
