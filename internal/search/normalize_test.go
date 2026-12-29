package search_test

import (
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/search"
)

// TestNormalizeAppliesNFKCCasefoldAndSpaceCollapse 锁定归一管线顺序：
// NFKC（兼容分解/全角折叠）→ Unicode casefold → 空白折叠为单个半角空格。
func TestNormalizeAppliesNFKCCasefoldAndSpaceCollapse(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"only_space", " \t\r\n", ""},
		{"fullwidth_latin", "ＭＩＫＵ", "miku"},
		{"casefold_upper", "MIKU", "miku"},
		{"casefold_sharp_s", "Straße", "strasse"},
		{"casefold_kelvin", "\u212Aelvin", "kelvin"},
		{"space_collapse", "  miku \t\n  fox  ", "miku fox"},
		{"ideographic_space", "\u3000小狐\u3000", "小狐"},
		{"mixed_widths", "Ｍｉｋｕ\u3000\u3000小狐", "miku 小狐"},
		{"cjk_unchanged", "小狐", "小狐"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := search.Normalize(tc.in); got != tc.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestNormalizeIsIdempotent 归一结果再归一必须稳定，否则 FilterHash 会抖动。
func TestNormalizeIsIdempotent(t *testing.T) {
	for _, in := range []string{"Ｍｉｋｕ　小狐", "Straße  TEst", "  a  b  "} {
		once := search.Normalize(in)
		if twice := search.Normalize(once); twice != once {
			t.Fatalf("Normalize not idempotent for %q: %q -> %q", in, once, twice)
		}
	}
}

// TestSearchKeyMatchesNormalize 检索键与归一必须是同一实现，避免两处漂移。
func TestSearchKeyMatchesNormalize(t *testing.T) {
	for _, in := range []string{"Ｍｉｋｕ", "Straße", " 小狐  Fox "} {
		if got, want := search.SearchKey(in), search.Normalize(in); got != want {
			t.Fatalf("SearchKey(%q) = %q, want %q", in, got, want)
		}
	}
}
