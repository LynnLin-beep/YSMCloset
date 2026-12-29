package classifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const maxAIResponseBytes = 1 << 20 // 1 MiB

// ErrTransient 标记可重试的上游暂态错误（网络抖动、超时、408/429/5xx）。
var ErrTransient = errors.New("classifier: transient upstream error")

// ImageInput 是多模态分类附带的单张模型贴图（data URI base64）。
type ImageInput struct {
	MediaType string
	Base64    string
}

// ClassifyPrompt 是喂给大模型的结构化上下文。
type ClassifyPrompt struct {
	ModelID       domain.ModelID `json:"modelId"`
	DisplayName   string         `json:"displayName"`
	GroupTitle    string         `json:"groupTitle,omitempty"`
	VersionLabel  string         `json:"versionLabel,omitempty"`
	FormatFamily  string         `json:"formatFamily,omitempty"`
	Notes         string         `json:"notes,omitempty"`
	ExistingTags  []TagRef       `json:"existingTags"`
	CandidateTags []TagRef       `json:"candidateTags"`
	// Images 仅在开启多模态视觉时填充，不序列化进文本 JSON 载荷。
	Images []ImageInput `json:"-"`
}

// TagRef 是传给提示词或返回的轻量标签视图。
type TagRef struct {
	ID   domain.TagID   `json:"id,omitempty"`
	Type domain.TagType `json:"type"`
	Name string         `json:"name"`
}

// RawClassification 是 AI 返回的原始结构化分类结果。
type RawClassification struct {
	Tags       []TagRef `json:"tags"`
	Confidence float64  `json:"confidence"`
	Reason     string   `json:"reason"`
}

// Provider 抽象底层 AI 推理调用，便于单测注入假实现或对接不同协议。
type Provider interface {
	Classify(ctx context.Context, prompt ClassifyPrompt) (*RawClassification, error)
}

// OpenAIClient 通过标准 OpenAI Chat Completions 兼容接口调用模型分类。
//
// 兼容 OpenAI、Gemini OpenAI 兼容端点、DeepSeek、Ollama、vLLM 等所有主流服务。
type OpenAIClient struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

// NewOpenAIClient 按配置构造 OpenAI 兼容客户端。
func NewOpenAIClient(cfg Config) *OpenAIClient {
	cfg = cfg.WithDefaults()
	return &OpenAIClient{
		BaseURL: cfg.BaseURL,
		APIKey:  cfg.APIKey,
		Model:   cfg.Model,
		HTTP:    &http.Client{Timeout: cfg.Timeout},
	}
}

const systemPrompt = `You are a Minecraft YSM (Yes Steve Model) library taxonomy classifier.
Given a model's metadata (and optional model texture images) plus the library's existing standard tags, return a strict JSON object with:
{
  "tags": [{"id": "optional-existing-tag-id", "type": "author|work|character|custom", "name": "tag name"}],
  "confidence": 0.0 to 1.0,
  "reason": "short explanation"
}
Rules:
1. Prefer matching existing candidateTags (include their exact "id", "type", and "name") to avoid duplicate tags.
2. NEVER output type "rating" (age ratings are human-controlled).
3. Only suggest tags clearly supported by the model metadata or attached texture images; if unsure, return fewer tags and a lower confidence.
4. Return ONLY valid JSON without extra prose.`

func (c *OpenAIClient) Classify(ctx context.Context, prompt ClassifyPrompt) (*RawClassification, error) {
	if strings.TrimSpace(c.BaseURL) == "" || strings.TrimSpace(c.Model) == "" {
		return nil, fmt.Errorf("classifier: AI base URL and model are required")
	}
	userPayload, err := json.Marshal(prompt)
	if err != nil {
		return nil, fmt.Errorf("classifier: marshal prompt: %w", err)
	}
	var userContent any = string(userPayload)
	if len(prompt.Images) > 0 {
		parts := make([]map[string]any, 0, 1+len(prompt.Images))
		parts = append(parts, map[string]any{
			"type": "text",
			"text": string(userPayload),
		})
		for _, img := range prompt.Images {
			if img.Base64 == "" || img.MediaType == "" {
				continue
			}
			parts = append(parts, map[string]any{
				"type": "image_url",
				"image_url": map[string]string{
					"url":    "data:" + img.MediaType + ";base64," + img.Base64,
					"detail": "low",
				},
			})
		}
		userContent = parts
	}
	body, err := json.Marshal(map[string]any{
		"model":       c.Model,
		"temperature": 0.1,
		"response_format": map[string]string{
			"type": "json_object",
		},
		"messages": []map[string]any{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userContent},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("classifier: marshal request: %w", err)
	}

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("classifier: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("classifier: call %s: %w", endpoint, err)
		}
		return nil, fmt.Errorf("%w: call %s: %w", ErrTransient, endpoint, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAIResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %w", ErrTransient, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := truncateUTF8(strings.TrimSpace(string(rawResp)), 300)
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return nil, fmt.Errorf("%w: upstream HTTP %d: %s", ErrTransient, resp.StatusCode, msg)
		}
		return nil, fmt.Errorf("classifier: upstream HTTP %d: %s", resp.StatusCode, msg)
	}

	var chatResp struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rawResp, &chatResp); err != nil {
		return nil, fmt.Errorf("classifier: decode chat response: %w", err)
	}
	if len(chatResp.Choices) == 0 {
		return nil, fmt.Errorf("classifier: empty choices from upstream")
	}

	rawContent, err := decodeMessageContent(chatResp.Choices[0].Message.Content)
	if err != nil {
		return nil, fmt.Errorf("classifier: decode message content: %w", err)
	}
	content := extractJSON(rawContent)
	var out RawClassification
	if err := json.Unmarshal([]byte(content), &out); err != nil {
		return nil, fmt.Errorf("classifier: decode classification JSON: %w", err)
	}
	return &out, nil
}

// decodeMessageContent 兼容 OpenAI 字符串 content 与部分代理返回的多模态分片数组 content。
func decodeMessageContent(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", errors.New("empty content")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		return s, nil
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, part := range parts {
			if part.Text != "" {
				sb.WriteString(part.Text)
			}
		}
		if sb.Len() == 0 {
			return "", errors.New("no text parts in content array")
		}
		return sb.String(), nil
	}
	return "", fmt.Errorf("unexpected content JSON token %q", trimmed[0])
}

// extractJSON 兼容本地/推理模型输出：清理 <think>...</think>、```json 围栏及外围说明文本。
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	// 剥离推理模型（如 DeepSeek-R1 / Qwen3）可能附带的思考块。
	for {
		start := strings.Index(s, "<think>")
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], "</think>")
		if end < 0 {
			break
		}
		s = strings.TrimSpace(s[:start] + s[start+end+len("</think>"):])
	}
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	if !strings.HasPrefix(s, "{") {
		first := strings.IndexByte(s, '{')
		last := strings.LastIndexByte(s, '}')
		if first >= 0 && last > first {
			s = strings.TrimSpace(s[first : last+1])
		}
	}
	return s
}

func truncateUTF8(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}
