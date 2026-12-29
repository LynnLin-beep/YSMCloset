package classifier

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// Options 控制单次分类是否落库、置信度门槛、多模态视觉与是否允许建新标签。
type Options struct {
	Apply           bool
	AllowCreateTags bool
	MinConfidence   float64
	// UseVision 为 nil 时继承 Config.Vision；非 nil 时按单次请求显式开关。
	UseVision *bool
}

// Result 是单模型 AI 分类的结构化报告（适用于 HTTP API、CLI、MCP 与后台作业日志）。
type Result struct {
	ModelID          domain.ModelID `json:"modelId"`
	DisplayName      string         `json:"displayName"`
	Confidence       float64        `json:"confidence"`
	Reason           string         `json:"reason,omitempty"`
	MatchedTags      []TagRef       `json:"matchedTags"`
	SuggestedNewTags []TagRef       `json:"suggestedNewTags"`
	AppliedTags      []TagRef       `json:"appliedTags"`
	Applied          bool           `json:"applied"`
	UsedVision       bool           `json:"usedVision,omitempty"`
	SkippedReason    string         `json:"skippedReason,omitempty"`
}

// Service 把 AI 推理与 YSMCloset 的用例层衔接起来，严格遵守 ACL、乐观锁与非受控标签红线。
type Service struct {
	App      app.Service
	Provider Provider
	Config   Config
}

// NewService 构造分类服务；未传 Provider 且配置启用时自动使用 OpenAIClient。
func NewService(application app.Service, cfg Config, provider Provider) *Service {
	cfg = cfg.WithDefaults()
	if provider == nil && cfg.Enabled() {
		provider = NewOpenAIClient(cfg)
	}
	return &Service{
		App:      application,
		Provider: provider,
		Config:   cfg,
	}
}

// ClassifyModel 对单个模型运行 AI 分类，并按 Options 决定仅返回建议或写入标签。
//
// 安全硬约束：
//   - 所有读写均经 app.Service 并携带真实 Principal（不绕过 ACL 与审计）；
//   - 严禁写入 domain.TagRating（受控年龄分级必须经人工审核流）。
func (s *Service) ClassifyModel(ctx context.Context, p domain.Principal, modelID domain.ModelID, opts Options) (*Result, error) {
	if s == nil || s.App == nil {
		return nil, errors.New("classifier: service not initialized")
	}
	if s.Provider == nil {
		return nil, errors.New("classifier: AI provider not configured (set YSMCLOSET_AI_BASE_URL and YSMCLOSET_AI_MODEL)")
	}
	if !p.IsEditor() {
		return nil, domain.ErrForbidden
	}

	detail, err := s.App.ModelDetail(ctx, p, modelID)
	if err != nil {
		return nil, err
	}

	candidates, err := s.loadCandidateTags(ctx, p)
	if err != nil {
		return nil, err
	}

	existingSet := make(map[domain.TagID]bool, len(detail.Tags))
	existingRefs := make([]TagRef, 0, len(detail.Tags))
	for _, t := range detail.Tags {
		existingSet[t.ID] = true
		if t.Type != domain.TagRating {
			existingRefs = append(existingRefs, TagRef{ID: t.ID, Type: t.Type, Name: t.Name})
		}
	}

	candidateRefs := make([]TagRef, 0, len(candidates))
	byID := make(map[domain.TagID]domain.Tag, len(candidates))
	byKey := make(map[string]domain.Tag, len(candidates))
	for _, t := range candidates {
		if t.Type == domain.TagRating {
			continue
		}
		byID[t.ID] = t
		byKey[tagLookupKey(t.Type, t.Name)] = t
		if t.Canonical != "" {
			byKey[string(t.Type)+"|"+t.Canonical] = t
		}
		candidateRefs = append(candidateRefs, TagRef{ID: t.ID, Type: t.Type, Name: t.Name})
	}

	useVision := s.Config.Vision
	if opts.UseVision != nil {
		useVision = *opts.UseVision
	}
	var previewImages []ImageInput
	if useVision {
		previewImages = s.loadPreviewImages(ctx, p, detail)
	}

	prompt := ClassifyPrompt{
		ModelID:       detail.ID,
		DisplayName:   detail.DisplayName,
		GroupTitle:    detail.GroupTitle,
		VersionLabel:  detail.VersionLabel,
		FormatFamily:  detail.FormatFamily,
		Notes:         detail.Notes,
		ExistingTags:  existingRefs,
		CandidateTags: candidateRefs,
		Images:        previewImages,
	}

	raw, err := s.Provider.Classify(ctx, prompt)
	if err != nil {
		return nil, err
	}

	res := &Result{
		ModelID:          detail.ID,
		DisplayName:      detail.DisplayName,
		Confidence:       clampConfidence(raw.Confidence),
		Reason:           strings.TrimSpace(raw.Reason),
		MatchedTags:      []TagRef{},
		SuggestedNewTags: []TagRef{},
		AppliedTags:      []TagRef{},
		UsedVision:       len(previewImages) > 0,
	}

	seenMatched := map[domain.TagID]bool{}
	seenNew := map[string]bool{}
	for _, item := range raw.Tags {
		// 硬红线：绝不采纳受控年龄分级标签。
		if !isClassifiableTagType(item.Type) {
			continue
		}
		name := strings.TrimSpace(item.Name)
		if item.ID != "" {
			if existing, ok := byID[item.ID]; ok {
				if !existingSet[existing.ID] && !seenMatched[existing.ID] {
					seenMatched[existing.ID] = true
					res.MatchedTags = append(res.MatchedTags, TagRef{
						ID:   existing.ID,
						Type: existing.Type,
						Name: existing.Name,
					})
				}
				continue
			}
		}
		if name == "" {
			continue
		}
		key := tagLookupKey(item.Type, name)
		if existing, ok := byKey[key]; ok {
			if !existingSet[existing.ID] && !seenMatched[existing.ID] {
				seenMatched[existing.ID] = true
				res.MatchedTags = append(res.MatchedTags, TagRef{
					ID:   existing.ID,
					Type: existing.Type,
					Name: existing.Name,
				})
			}
			continue
		}
		// 词表超长（>MaxCandidateTags）时，回查一次 Suggest 避免把已有规范标签误判为新标签。
		if existing, ok := s.lookupExactTag(ctx, p, item.Type, name); ok {
			byKey[key] = existing
			byID[existing.ID] = existing
			if !existingSet[existing.ID] && !seenMatched[existing.ID] {
				seenMatched[existing.ID] = true
				res.MatchedTags = append(res.MatchedTags, TagRef{
					ID:   existing.ID,
					Type: existing.Type,
					Name: existing.Name,
				})
			}
			continue
		}
		if !seenNew[key] {
			seenNew[key] = true
			res.SuggestedNewTags = append(res.SuggestedNewTags, TagRef{
				Type: item.Type,
				Name: name,
			})
		}
	}

	if !opts.Apply {
		res.SkippedReason = "dry_run"
		return res, nil
	}

	minConf := opts.MinConfidence
	if minConf <= 0 {
		minConf = s.Config.MinConfidence
	}
	if res.Confidence < minConf {
		res.SkippedReason = fmt.Sprintf("confidence %.2f below threshold %.2f", res.Confidence, minConf)
		return res, nil
	}

	addIDs := make([]domain.TagID, 0, len(res.MatchedTags)+len(res.SuggestedNewTags))
	appliedRefs := make([]TagRef, 0, len(res.MatchedTags)+len(res.SuggestedNewTags))
	for _, m := range res.MatchedTags {
		addIDs = append(addIDs, m.ID)
		appliedRefs = append(appliedRefs, m)
	}

	if opts.AllowCreateTags && p.IsAdmin() {
		for _, sug := range res.SuggestedNewTags {
			created, err := s.App.CreateTag(ctx, p, sug.Type, sug.Name)
			if err != nil {
				// 并发创建冲突时反查已存在的同名规范标签并复用，避免静默丢失。
				if errors.Is(err, domain.ErrConflict) {
					if existing, ok := s.lookupExactTag(ctx, p, sug.Type, sug.Name); ok {
						created = &existing
						err = nil
					}
				}
			}
			if err != nil || created == nil {
				continue
			}
			if !existingSet[created.ID] && !seenMatched[created.ID] {
				seenMatched[created.ID] = true
				addIDs = append(addIDs, created.ID)
				appliedRefs = append(appliedRefs, TagRef{
					ID:   created.ID,
					Type: created.Type,
					Name: created.Name,
				})
			}
		}
	}

	if len(addIDs) == 0 {
		res.SkippedReason = "no_applicable_tags"
		return res, nil
	}

	if _, err := s.App.PatchModel(ctx, p, detail.ID, detail.RowVersion, app.PatchRequest{
		AddTags: addIDs,
	}); err != nil {
		return nil, err
	}
	res.Applied = true
	res.AppliedTags = appliedRefs
	return res, nil
}

// loadCandidateTags 拉取非受控规范标签词表。
// 管理员优先走 Tags 全量分页，编辑者退回 Suggest 取常用标签。
func (s *Service) loadCandidateTags(ctx context.Context, p domain.Principal) ([]domain.Tag, error) {
	limit := s.Config.MaxCandidateTags
	if limit <= 0 {
		limit = DefaultMaxCandidateTags
	}
	if p.IsAdmin() {
		tags, err := s.App.Tags(ctx, p, nil, "", limit)
		if err != nil {
			return nil, err
		}
		out := make([]domain.Tag, 0, len(tags))
		for _, t := range tags {
			if isClassifiableTagType(t.Type) {
				out = append(out, t)
			}
		}
		return out, nil
	}
	// 非管理员无法调用管理端 Tags 接口，改用 Suggest 拉取可见词表。
	types := []domain.TagType{domain.TagAuthor, domain.TagWork, domain.TagCharacter, domain.TagCustom}
	sugs, err := s.App.Suggest(ctx, p, "", types, limit)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Tag, 0, len(sugs))
	for _, sg := range sugs {
		if !isClassifiableTagType(sg.Type) {
			continue
		}
		out = append(out, domain.Tag{
			ID:        sg.TagID,
			Type:      sg.Type,
			Name:      sg.Name,
			Canonical: textnorm.Normalize(sg.Name),
		})
	}
	return out, nil
}

func isClassifiableTagType(t domain.TagType) bool {
	switch t {
	case domain.TagAuthor, domain.TagWork, domain.TagCharacter, domain.TagCustom:
		return true
	default:
		return false
	}
}

func tagLookupKey(t domain.TagType, name string) string {
	return string(t) + "|" + textnorm.Normalize(name)
}

func (s *Service) lookupExactTag(ctx context.Context, p domain.Principal, typ domain.TagType, name string) (domain.Tag, bool) {
	want := textnorm.Normalize(name)
	if want == "" {
		return domain.Tag{}, false
	}
	sugs, err := s.App.Suggest(ctx, p, name, []domain.TagType{typ}, 10)
	if err != nil {
		return domain.Tag{}, false
	}
	for _, sg := range sugs {
		if sg.Type == typ && textnorm.Normalize(sg.Name) == want {
			return domain.Tag{
				ID:        sg.TagID,
				Type:      sg.Type,
				Name:      sg.Name,
				Canonical: want,
			}, true
		}
	}
	return domain.Tag{}, false
}

func clampConfidence(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if math.IsInf(v, 1) || v > 1 {
		return 1
	}
	return v
}

// loadPreviewImages 通过 app.Service.Preview / PreviewResource（受 ACL 约束）提取至多
// MaxVisionImages 张 PNG/JPEG 贴图；预览不存在、无贴图或超体积时静默降级为纯文本分类。
func (s *Service) loadPreviewImages(ctx context.Context, p domain.Principal, detail *domain.ModelDetail) []ImageInput {
	if detail == nil {
		return nil
	}
	var revID domain.RevisionID
	adminRoute := false
	switch {
	case detail.Published != nil && detail.Published.ID != "":
		revID = detail.Published.ID
	case detail.Candidate != nil && detail.Candidate.ID != "" && p.IsAdmin():
		revID = detail.Candidate.ID
		adminRoute = true
	default:
		return nil
	}

	bundle, err := s.App.Preview(ctx, p, detail.ID, revID, adminRoute)
	if err != nil || bundle == nil || len(bundle.Resources) == 0 {
		return nil
	}

	maxBytes := s.Config.MaxImageBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxImageBytes
	}

	images := make([]ImageInput, 0, MaxVisionImages)
	for _, art := range bundle.Resources {
		if len(images) >= MaxVisionImages {
			break
		}
		if art.Kind != "texture" {
			continue
		}
		mime := normalizeVisionMediaType(art.MediaType)
		if mime == "" {
			continue
		}
		if art.SizeBytes > 0 && art.SizeBytes > maxBytes {
			continue
		}
		res, err := s.App.PreviewResource(ctx, p, detail.ID, revID, string(art.ID), adminRoute)
		if err != nil || res == nil || res.Open == nil {
			continue
		}
		data, err := res.Open()
		if err != nil || len(data) == 0 || int64(len(data)) > maxBytes {
			continue
		}
		if resMime := normalizeVisionMediaType(res.MediaType); resMime != "" {
			mime = resMime
		}
		images = append(images, ImageInput{
			MediaType: mime,
			Base64:    base64.StdEncoding.EncodeToString(data),
		})
	}
	return images
}

func normalizeVisionMediaType(raw string) string {
	mediaType := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexByte(mediaType, ';'); idx >= 0 {
		mediaType = strings.TrimSpace(mediaType[:idx])
	}
	switch mediaType {
	case "image/png":
		return "image/png"
	case "image/jpeg", "image/jpg":
		return "image/jpeg"
	default:
		return ""
	}
}
