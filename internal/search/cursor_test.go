package search_test

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

func samplePosition() domain.CursorPosition {
	return domain.CursorPosition{
		UpdatedAtMicro: 1_700_000_000_123_456,
		ModelID:        "m-1",
		FilterHash:     search.FilterHash(domain.Filters{Author: []domain.TagID{"a"}}, "miku"),
		UserID:         "u-1",
		PolicyEpoch:    7,
		CatalogEpoch:   9,
	}
}

func samplePrincipal() domain.Principal {
	return domain.Principal{UserID: "u-1", Username: "miku", Role: domain.RoleViewer, Active: true}
}

func TestCodecRoundTrip(t *testing.T) {
	codec := search.NewCodec()
	pos := samplePosition()
	got, err := codec.Decode(codec.Encode(pos))
	if err != nil {
		t.Fatalf("Decode 失败: %v", err)
	}
	if got != pos {
		t.Fatalf("往返不一致:\n got %+v\nwant %+v", got, pos)
	}
}

// TestEncodeIsURLSafeNoPadding 游标会出现在查询串里，必须是 base64url 且无填充。
func TestEncodeIsURLSafeNoPadding(t *testing.T) {
	enc := search.NewCodec().Encode(samplePosition())
	if enc == "" {
		t.Fatal("Encode 返回空串")
	}
	if strings.ContainsAny(enc, "=+/") {
		t.Fatalf("游标 %q 含非 base64url 字符", enc)
	}
	if _, err := base64.RawURLEncoding.DecodeString(enc); err != nil {
		t.Fatalf("游标不是合法 base64url: %v", err)
	}
}

// TestDecodeRejectsMalformedCursors 任何损坏都收敛为 ErrCursorStale，不泄漏解析细节。
func TestDecodeRejectsMalformedCursors(t *testing.T) {
	codec := search.NewCodec()
	full := samplePosition()
	fullJSON := codec.Encode(full)
	cases := map[string]string{
		"empty":         "",
		"not_base64":    "!!!not-base64!!!",
		"not_json":      base64.RawURLEncoding.EncodeToString([]byte("not json at all")),
		"empty_object":  base64.RawURLEncoding.EncodeToString([]byte("{}")),
		"missing_user":  base64.RawURLEncoding.EncodeToString([]byte(`{"modelId":"m-1","filterHash":"h"}`)),
		"missing_model": base64.RawURLEncoding.EncodeToString([]byte(`{"userId":"u-1","filterHash":"h"}`)),
		"missing_hash":  base64.RawURLEncoding.EncodeToString([]byte(`{"userId":"u-1","modelId":"m-1"}`)),
		"truncated":     fullJSON[:len(fullJSON)/2],
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := codec.Decode(in); !errors.Is(err, domain.ErrCursorStale) {
				t.Fatalf("Decode(%q) err = %v, want domain.ErrCursorStale", in, err)
			}
		})
	}
}

func TestValidateAcceptsMatchingCursor(t *testing.T) {
	pos := samplePosition()
	if err := search.NewCodec().Validate(pos, pos.FilterHash, samplePrincipal(), pos.PolicyEpoch, pos.CatalogEpoch); err != nil {
		t.Fatalf("匹配的游标应通过, got %v", err)
	}
}

// TestValidateRejectsStaleCursors 五种失效：换用户、换筛选/关键词、换收敛模式、策略代次、目录代次。
func TestValidateRejectsStaleCursors(t *testing.T) {
	pos := samplePosition()
	other := samplePrincipal()
	other.UserID = "u-2"
	cases := []struct {
		name   string
		pos    domain.CursorPosition
		hash   string
		prin   domain.Principal
		pe, ce int64
	}{
		{name: "cross_user", pos: pos, hash: pos.FilterHash, prin: other, pe: pos.PolicyEpoch, ce: pos.CatalogEpoch},
		{name: "cross_filter", pos: pos, hash: search.FilterHash(domain.Filters{Author: []domain.TagID{"b"}}, "miku"), prin: samplePrincipal(), pe: pos.PolicyEpoch, ce: pos.CatalogEpoch},
		{name: "cross_query", pos: pos, hash: search.FilterHash(domain.Filters{Author: []domain.TagID{"a"}}, "kitsune"), prin: samplePrincipal(), pe: pos.PolicyEpoch, ce: pos.CatalogEpoch},
		// 收敛模式维度：app 在过滤哈希前加 `g:`/`u:` 前缀把模式绑进游标，
		// 因此模式一换哈希就不等（游标只在同模式内可续页）。这里直接验证前缀参与比较，
		// 不依赖 app 包（catalog/search 不感知模式语义，只把哈希当不透明字符串）。
		{name: "cross_grouped_mode", pos: pos, hash: "u:" + pos.FilterHash, prin: samplePrincipal(), pe: pos.PolicyEpoch, ce: pos.CatalogEpoch},
		{name: "policy_epoch", pos: pos, hash: pos.FilterHash, prin: samplePrincipal(), pe: pos.PolicyEpoch + 1, ce: pos.CatalogEpoch},
		{name: "catalog_epoch", pos: pos, hash: pos.FilterHash, prin: samplePrincipal(), pe: pos.PolicyEpoch, ce: pos.CatalogEpoch + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := search.NewCodec().Validate(tc.pos, tc.hash, tc.prin, tc.pe, tc.ce); !errors.Is(err, domain.ErrCursorStale) {
				t.Fatalf("err = %v, want domain.ErrCursorStale", err)
			}
		})
	}
}

// TestValidateRejectsIncompleteCursor 手工构造的残缺游标不得被当作合法续页位置。
func TestValidateRejectsIncompleteCursor(t *testing.T) {
	codec := search.NewCodec()
	pos := domain.CursorPosition{UpdatedAtMicro: 1, ModelID: "m-1", PolicyEpoch: 1, CatalogEpoch: 1}
	if err := codec.Validate(pos, pos.FilterHash, samplePrincipal(), 1, 1); !errors.Is(err, domain.ErrCursorStale) {
		t.Fatalf("缺少 userId/filterHash 的游标应失效, got %v", err)
	}
}

func TestFilterHashIsStable(t *testing.T) {
	f := domain.Filters{
		Author:    []domain.TagID{"a1", "a2"},
		Work:      []domain.TagID{"w1"},
		Character: []domain.TagID{"c1"},
		Rating:    []domain.TagID{"r1"},
		Custom:    []domain.TagID{"x1"},
	}
	h1 := search.FilterHash(f, "miku 小狐")
	h2 := search.FilterHash(f, "miku 小狐")
	if h1 != h2 {
		t.Fatalf("同一输入两次哈希不同: %q vs %q", h1, h2)
	}
	if len(h1) != 64 || strings.Trim(h1, "0123456789abcdef") != "" {
		t.Fatalf("哈希应为 64 位十六进制, got %q", h1)
	}
}

// TestFilterHashIgnoresValueOrder OR 语义下同集合不同顺序必须同哈希，否则翻页会误判失效。
func TestFilterHashIgnoresValueOrder(t *testing.T) {
	a := search.FilterHash(domain.Filters{Author: []domain.TagID{"a1", "a2"}}, "miku")
	b := search.FilterHash(domain.Filters{Author: []domain.TagID{"a2", "a1", "a1"}}, "miku")
	if a != b {
		t.Fatalf("顺序/重复不应影响哈希: %q vs %q", a, b)
	}
	if c := search.FilterHash(domain.Filters{Author: nil}, "miku"); c == a {
		t.Fatal("空筛选与有筛选的哈希不应相同")
	}
}

// TestFilterHashIsSensitiveToEveryDimension 筛选或关键词任一变化都必须换哈希。
func TestFilterHashIsSensitiveToEveryDimension(t *testing.T) {
	base := search.FilterHash(domain.Filters{Author: []domain.TagID{"a1"}}, "miku")
	variants := map[string]string{
		"add_author":  search.FilterHash(domain.Filters{Author: []domain.TagID{"a1", "a2"}}, "miku"),
		"other_type":  search.FilterHash(domain.Filters{Work: []domain.TagID{"a1"}}, "miku"),
		"add_facet":   search.FilterHash(domain.Filters{Author: []domain.TagID{"a1"}, Work: []domain.TagID{"w1"}}, "miku"),
		"other_query": search.FilterHash(domain.Filters{Author: []domain.TagID{"a1"}}, "kitsune"),
		"empty_query": search.FilterHash(domain.Filters{Author: []domain.TagID{"a1"}}, ""),
		"other_value": search.FilterHash(domain.Filters{Author: []domain.TagID{"a2"}}, "miku"),
	}
	seen := map[string]string{base: "base"}
	for name, h := range variants {
		if prev, dup := seen[h]; dup {
			t.Fatalf("%s 与 %s 哈希相同（%q），筛选敏感度不足", name, prev, h)
		}
		seen[h] = name
	}
}

// TestFilterHashUsesNormalizedQuery 检索本身大小写/全角不敏感，哈希也必须同步归一。
func TestFilterHashUsesNormalizedQuery(t *testing.T) {
	a := search.FilterHash(domain.Filters{}, "ＭＩＫＵ")
	b := search.FilterHash(domain.Filters{}, "miku")
	if a != b {
		t.Fatalf("等价查询应同哈希: %q vs %q", a, b)
	}
}

// TestCursorOffsetHint 钉住代表 id 快照（设计稿 §11.3）新增的 offset 提示：
//
//   - 它随游标原样往返（客户端无感：游标仍是不透明字符串）；
//   - 它**不削弱**校验：Validate 仍逐条比对 user/filterHash/两个代次，带 offset 的
//     过期游标照样 ErrCursorStale；
//   - 零值不带进 JSON（`Offset` 是"跳到第几行"的加速提示，缺省 = 没有提示；命中路径
//     必须自己核对 (updatedAt,id) 与下标的行是否一致，见 app/searchcache.go）。
//
// 为什么 offset 只做"提示"而不是正确性的依据：快照随时可能被淘汰/重建，游标里的
// 下标只在"快照没变"时有效；把它当权威就等于让一次缓存淘汰变成一串错页。
func TestCursorOffsetHint(t *testing.T) {
	codec := search.NewCodec()

	pos := samplePosition()
	pos.Offset = 42
	got, err := codec.Decode(codec.Encode(pos))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.Offset != 42 {
		t.Fatalf("Offset = %d, want 42（提示必须原样往返）", got.Offset)
	}
	if got.UpdatedAtMicro != pos.UpdatedAtMicro || got.ModelID != pos.ModelID {
		t.Fatalf("排序位置被 offset 带歪了: %+v", got)
	}

	// 校验口径不变：带 offset 的游标仍必须通过 user/filterHash/两代次。
	hash := pos.FilterHash
	if err := codec.Validate(got, hash, samplePrincipal(), pos.PolicyEpoch, pos.CatalogEpoch); err != nil {
		t.Fatalf("同一请求 + 同一代次的游标被拒: %v", err)
	}
	if err := codec.Validate(got, hash, samplePrincipal(), pos.PolicyEpoch, pos.CatalogEpoch+1); !errors.Is(err, domain.ErrCursorStale) {
		t.Fatalf("catalogEpoch 变化仍被接受（offset 不得削弱代次绑定）: %v", err)
	}

	// 零值不写进 JSON：缺失即"没有提示"。
	zero := samplePosition()
	raw, err := base64.RawURLEncoding.DecodeString(codec.Encode(zero))
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	if strings.Contains(string(raw), "offset") {
		t.Fatalf("offset=0 被写进了游标 JSON：%s", raw)
	}
	if got, err := codec.Decode(codec.Encode(zero)); err != nil || got.Offset != 0 {
		t.Fatalf("无提示游标的 Offset = %d, err = %v", got.Offset, err)
	}
}
