package httpapi

import (
	"net/http"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// maxPackageVersionLen 是绑定声明版本的长度上限（不解析语义，只保存声明）。
const maxPackageVersionLen = 64

// createBindingBody 是 POST /admin/bindings 的请求体。
type createBindingBody struct {
	PackageSourceID string `json:"packageSourceId"`
	PlainSourceID   string `json:"plainSourceId"`
	PackageVersion  string `json:"packageVersion,omitempty"`
}

// bindings 处理 GET /admin/bindings：列出绑定（含已失效）。
func (s *server) bindings(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	items, err := s.svc.Bindings(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, nonNil(items))
}

// createBinding 处理 POST /admin/bindings：把不可解码原包绑定到明文预览源。
//
// 摘要由用例层从来源记录里取，**不接受客户端声明**——否则绑定可以被伪造成
// 「任意内容都算这个原包」。
func (s *server) createBinding(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	var body createBindingBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	var fields []domain.FieldError
	if body.PackageSourceID == "" {
		fields = append(fields, domain.FieldError{Field: "packageSourceId", Reason: "REQUIRED"})
	}
	if body.PlainSourceID == "" {
		fields = append(fields, domain.FieldError{Field: "plainSourceId", Reason: "REQUIRED"})
	}
	if utf8.RuneCountInString(body.PackageVersion) > maxPackageVersionLen {
		fields = append(fields, domain.FieldError{Field: "packageVersion", Reason: "LENGTH"})
	}
	if len(fields) > 0 {
		s.fail(w, r, invalidFields(fields...))
		return
	}
	binding, err := s.svc.CreateBinding(r.Context(), *p,
		domain.SourceID(body.PackageSourceID), domain.SourceID(body.PlainSourceID), body.PackageVersion)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, binding)
}

// revokeBinding 处理 DELETE /admin/bindings/{id}：主动失效绑定。
func (s *server) revokeBinding(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	if err := s.svc.RevokeBinding(r.Context(), *p, id); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
