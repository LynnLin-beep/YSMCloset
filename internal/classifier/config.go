package classifier

import (
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultTimeout 是单次 AI 分类请求超时上限。
	DefaultTimeout = 45 * time.Second
	// DefaultMinConfidence 是自动应用标签的默认置信度门槛（0.0–1.0）。
	DefaultMinConfidence = 0.75
	// DefaultMaxCandidateTags 是送进提示词的规范标签词表上限，控制 token 消耗。
	DefaultMaxCandidateTags = 200
	// DefaultMaxImageBytes 是单张预览贴图编码进多模态请求的体积上限（512 KiB）。
	DefaultMaxImageBytes = 512 * 1024
	// MaxVisionImages 是单次多模态分类最多附带的预览贴图张数。
	MaxVisionImages = 2
)

// Config 是内置 AI 分类器的运行配置。
//
// 默认 fail-closed：未配置 BaseURL 或 Model 时视为关闭，绝不向外发请求。
// APIKey 允许为空，以便直连本机 Ollama / vLLM 等无需鉴权的 OpenAI 兼容端点。
type Config struct {
	BaseURL          string
	APIKey           string
	Model            string
	Timeout          time.Duration
	MinConfidence    float64
	AllowCreateTags  bool
	AutoApply        bool
	Vision           bool
	MaxImageBytes    int64
	MaxCandidateTags int
}

// Enabled 报告是否具备发起 AI 分类请求的最小配置。
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.Model) != ""
}

// WithDefaults 填补未设置的合理默认值。
func (c Config) WithDefaults() Config {
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.Model = strings.TrimSpace(c.Model)
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MinConfidence <= 0 || c.MinConfidence > 1 {
		c.MinConfidence = DefaultMinConfidence
	}
	if c.MaxCandidateTags <= 0 {
		c.MaxCandidateTags = DefaultMaxCandidateTags
	}
	if c.MaxImageBytes <= 0 {
		c.MaxImageBytes = DefaultMaxImageBytes
	}
	return c
}

// ConfigFromEnv 从环境变量加载 AI 分类器配置。
func ConfigFromEnv() Config {
	cfg := Config{
		BaseURL:         os.Getenv("YSMCLOSET_AI_BASE_URL"),
		APIKey:          os.Getenv("YSMCLOSET_AI_API_KEY"),
		Model:           os.Getenv("YSMCLOSET_AI_MODEL"),
		AllowCreateTags: parseBoolEnv("YSMCLOSET_AI_ALLOW_CREATE_TAGS"),
		AutoApply:       parseBoolEnv("YSMCLOSET_AI_AUTO_APPLY"),
		Vision:          parseBoolEnv("YSMCLOSET_AI_VISION"),
	}
	if raw := strings.TrimSpace(os.Getenv("YSMCLOSET_AI_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.Timeout = d
		} else if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			cfg.Timeout = time.Duration(secs) * time.Second
		}
	}
	if raw := strings.TrimSpace(os.Getenv("YSMCLOSET_AI_MIN_CONFIDENCE")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && v <= 1 {
			cfg.MinConfidence = v
		}
	}
	if raw := strings.TrimSpace(os.Getenv("YSMCLOSET_AI_MAX_IMAGE_BYTES")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 16*1024 && v <= 4*1024*1024 {
			cfg.MaxImageBytes = v
		}
	}
	return cfg.WithDefaults()
}

func parseBoolEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}
