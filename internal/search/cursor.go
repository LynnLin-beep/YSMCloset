package search

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Codec 编解码检索游标。
//
// 游标是不透明的 base64url(JSON)，绑定排序位置与四类失效维度
// （筛选/关键词哈希、用户、策略代次、目录代次）。Codec 无状态。
type Codec struct{}

// NewCodec 构造游标编解码器。
func NewCodec() *Codec { return &Codec{} }

// Encode 把续页位置编码为 URL 安全的游标（base64url，无填充）。
func (c *Codec) Encode(pos domain.CursorPosition) string {
	raw, err := json.Marshal(pos)
	if err != nil {
		// CursorPosition 只含字符串与整数，json.Marshal 不会失败；
		// 真出现时返回空串，让 Decode 侧统一按 ErrCursorStale 处理。
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// Decode 解析游标。任何损坏（空串、非法 base64、非法 JSON、关键字段缺失）
// 一律返回 domain.ErrCursorStale，不泄漏解析细节。
func (c *Codec) Decode(s string) (domain.CursorPosition, error) {
	var pos domain.CursorPosition
	if s == "" {
		return pos, domain.ErrCursorStale
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return domain.CursorPosition{}, domain.ErrCursorStale
	}
	if err := json.Unmarshal(raw, &pos); err != nil {
		return domain.CursorPosition{}, domain.ErrCursorStale
	}
	// 关键绑定字段缺失说明游标不是本服务签发的（或已被裁剪），视为失效。
	if pos.UserID == "" || pos.ModelID == "" || pos.FilterHash == "" {
		return domain.CursorPosition{}, domain.ErrCursorStale
	}
	return pos, nil
}

// Validate 校验游标仍然适用于当前请求与代次。
//
// 跨用户、跨筛选/关键词、跨策略代次、跨目录代次一律 domain.ErrCursorStale
// （对外 409 CURSOR_STALE，前端重新从第一页查询）。
func (c *Codec) Validate(pos domain.CursorPosition, hash string, p domain.Principal, policyEpoch, catalogEpoch int64) error {
	switch {
	case pos.UserID == "", pos.UserID != string(p.UserID):
		return domain.ErrCursorStale
	case pos.FilterHash == "", hash == "", pos.FilterHash != hash:
		return domain.ErrCursorStale
	case pos.PolicyEpoch != policyEpoch:
		return domain.ErrCursorStale
	case pos.CatalogEpoch != catalogEpoch:
		return domain.ErrCursorStale
	}
	return nil
}

// FilterHash 计算筛选与关键词绑定的稳定摘要。
//
// 序列化规则：分面顺序固定为 domain.FacetTypes，每个分面的标签 ID 去重后
// 按字典序排序（OR 语义下顺序无语义），关键词取归一结果；字段用
// strconv.Quote 转义以免分隔符碰撞。因此同一逻辑条件的哈希恒定，
// 任一维度变化都会换哈希。
func FilterHash(f domain.Filters, rawQuery string) string {
	var b strings.Builder
	b.WriteString("q=")
	b.WriteString(strconv.Quote(Normalize(rawQuery)))
	b.WriteByte('\n')

	for _, typ := range domain.FacetTypes {
		ids := dedupeIDs(f.ForType(typ))
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		b.WriteString(string(typ))
		b.WriteByte('=')
		for i, id := range ids {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(string(id)))
		}
		b.WriteByte('\n')
	}

	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
