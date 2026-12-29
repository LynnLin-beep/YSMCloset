package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"

	"github.com/LynnLin-beep/YSMCloset/internal/classifier"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	codeAINotConfigured    = "AI_NOT_CONFIGURED"
	msgAINotConfigured     = "AI classifier is not configured"
	codeServiceUnavailable = "SERVICE_UNAVAILABLE"
	msgServiceUnavailable  = "AI service temporarily unavailable"
)

type classifyRequestBody struct {
	Apply           bool     `json:"apply"`
	AllowCreateTags bool     `json:"allowCreateTags"`
	MinConfidence   *float64 `json:"minConfidence,omitempty"`
	UseVision       *bool    `json:"useVision,omitempty"`
}

// classifyModel 处理 POST /models/{id}/classify：调用内置 AI 分类器返回标签建议或直接应用。
func (s *server) classifyModel(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	if !p.IsEditor() {
		s.fail(w, r, domain.ErrForbidden)
		return
	}
	if s.cfg.Classifier == nil || s.cfg.Classifier.Provider == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorBody{
			Code:      codeAINotConfigured,
			Message:   msgAINotConfigured,
			RequestID: requestIDFrom(r.Context()),
		})
		return
	}

	var body classifyRequestBody
	if err := s.decodeOptionalBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}

	opts := classifier.Options{
		Apply:           body.Apply,
		AllowCreateTags: body.AllowCreateTags,
		UseVision:       body.UseVision,
	}
	if body.MinConfidence != nil {
		v := *body.MinConfidence
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 1 {
			s.fail(w, r, invalid("minConfidence", "RANGE"))
			return
		}
		opts.MinConfidence = v
	}

	res, err := s.cfg.Classifier.ClassifyModel(r.Context(), *p, id, opts)
	if err != nil {
		if errors.Is(err, classifier.ErrTransient) {
			s.cfg.Logf("httpapi: transient AI error serving %s %s: %v", r.Method, r.URL.Path, err)
			writeJSON(w, http.StatusServiceUnavailable, errorBody{
				Code:      codeServiceUnavailable,
				Message:   msgServiceUnavailable,
				RequestID: requestIDFrom(r.Context()),
			})
			return
		}
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// decodeOptionalBody 解析可选 JSON 请求体：空 body 视为零值，非空时严格校验字段与 1 MiB 上限。
func (s *server) decodeOptionalBody(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	if r.ContentLength > s.cfg.MaxBodyBytes {
		return errPayloadTooLarge
	}
	body := http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errPayloadTooLarge
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return domain.NewValidation(domain.FieldError{Field: "body", Reason: "INVALID"})
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return domain.NewValidation(domain.FieldError{Field: "body", Reason: "MULTIPLE_VALUES"})
	}
	return nil
}
