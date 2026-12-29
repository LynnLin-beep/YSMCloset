package httpapi

// 下载端点的响应头/文案是"契约的一部分"，用取值函数级测试锁住；
// 端到端行为（200/403/404/413、审计、临时文件）由 tests/acceptance/m5_download_test.go 覆盖。

import (
	"strings"
	"testing"
)

// TestContentDispositionRFC6266 锁定 RFC 6266 的双写法：
// ASCII 兜底给旧客户端，filename* 给中文/非 ASCII 名字（curl -OJ 直接落成原名）。
func TestContentDispositionRFC6266(t *testing.T) {
	cases := []struct {
		name      string
		wantASCII string
		wantStar  string
	}{
		{"model_a.zip", "model_a.zip", "model_a.zip"},
		{"中文模型.zip", "____.zip", "%E4%B8%AD%E6%96%87%E6%A8%A1%E5%9E%8B.zip"},
		{`a"b.zip`, "a_b.zip", "a%22b.zip"},
		{"a b.zip", "a b.zip", "a%20b.zip"},
		{"a\r\nb.zip", "a__b.zip", "a%0D%0Ab.zip"},
		{"", "package", ""},
	}
	for _, c := range cases {
		got := contentDisposition(c.name)
		if !strings.HasPrefix(got, `attachment; filename="`) {
			t.Fatalf("%q: %q 必须以 attachment; filename= 开头", c.name, got)
		}
		want := `attachment; filename="` + c.wantASCII + `"; filename*=UTF-8''` + c.wantStar
		if got != want {
			t.Fatalf("contentDisposition(%q) = %q, want %q", c.name, got, want)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("%q: 头部不得含 CR/LF", c.name)
		}
	}
}

// TestASCIINameNeverBreaksQuoting：ASCII 兜底里不允许出现能打断 quoted-string 的字符。
func TestASCIINameNeverBreaksQuoting(t *testing.T) {
	for _, in := range []string{`a"b`, `a\b`, "a\tb", "a\x00b", "模型/../x"} {
		got := asciiFallbackName(in)
		if strings.ContainsAny(got, "\"\\\r\n\t\x00") {
			t.Fatalf("asciiFallbackName(%q) = %q，含有会破坏 quoted-string 的字符", in, got)
		}
	}
}

// TestEncodeRFC5987 只保留 attr-char，其余（含空格、引号、% 与中文）全部百分号编码。
func TestEncodeRFC5987(t *testing.T) {
	cases := map[string]string{
		"abcXYZ019":        "abcXYZ019",
		"a-b_c.d~e":        "a-b_c.d~e",
		"a b":              "a%20b",
		`a"b`:              "a%22b",
		"a%b":              "a%25b",
		"中文":               "%E4%B8%AD%E6%96%87",
		"a!b#c$d&e+f^`|~":  "a!b#c$d&e+f^`|~", // RFC 5987 的 attr-char 不编码
		"a(b)/c:d;e=f?g@h": "a%28b%29%2Fc%3Ad%3Be%3Df%3Fg%40h",
	}
	for in, want := range cases {
		if got := encodeRFC5987(in); got != want {
			t.Fatalf("encodeRFC5987(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestMsgPackageTooLargeIsDedicated 锁定"下载超限"与"请求体超限"不是同一句话：
// 两者处置完全不同（换版本/调上限 vs 分页/缩小请求）。
func TestMsgPackageTooLargeIsDedicated(t *testing.T) {
	if msgPackageTooLarge == msgPayloadTooLarge {
		t.Fatal("下载 413 不能复用请求体 413 的文案")
	}
	if strings.Contains(strings.ToLower(msgPackageTooLarge), "request body") {
		t.Fatalf("msgPackageTooLarge = %q，不应提到 request body", msgPackageTooLarge)
	}
}

// TestMsgPackageTooManyEntriesIsDedicated 锁定"条目数超限"与"体积超限"文案不同：
// 前者调 YSMCLOSET_PACKAGE_MAX_BYTES 解决不了（资源保护），必须能一眼区分。
func TestMsgPackageTooManyEntriesIsDedicated(t *testing.T) {
	if msgPackageTooManyEntries == msgPackageTooLarge {
		t.Fatal("条目数超限必须有自己的文案，不能复用 size limit")
	}
	if strings.Contains(strings.ToLower(msgPackageTooManyEntries), "size limit") {
		t.Fatalf("msgPackageTooManyEntries = %q，不应提到 size limit", msgPackageTooManyEntries)
	}
}

func TestContentDispositionSanitizesPathSeparators(t *testing.T) {
	got := contentDisposition("../dir/model\\v1.ysm")
	if strings.Contains(got, `filename="../`) || strings.Contains(got, `filename=".._dir/model`) {
		t.Fatalf("contentDisposition kept path separator in filename: %q", got)
	}
	if !strings.Contains(got, `filename=".._dir_model_v1.ysm"`) {
		t.Fatalf("unexpected fallback filename: %q", got)
	}
}
