package search_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/search"
)

// wordOnly 是进入 FTS 前缀分支的词单元不变量：只有字母/数字/组合符号。
// 查询语法字符（- * " ( ) : 及空白）一律不得出现，否则会变成 FTS5 语法。
var wordOnly = regexp.MustCompile(`^[\p{L}\p{N}\p{M}]+$`)

func mustParse(t *testing.T, raw string, f domain.Filters, limit int) domain.SearchSpec {
	t.Helper()
	spec, err := search.NewParser().Parse(raw, f, limit)
	if err != nil {
		t.Fatalf("Parse(%q) 返回错误: %v", raw, err)
	}
	return spec
}

func TestParseChineseGoesToLiteralBranch(t *testing.T) {
	spec := mustParse(t, "小狐", domain.Filters{}, 20)
	if len(spec.PrefixTerms) != 0 {
		t.Fatalf("PrefixTerms = %v, want empty", spec.PrefixTerms)
	}
	assertStrings(t, "CJKLiterals", spec.CJKLiterals, []string{"小狐"})
}

func TestParseJapaneseGoesToLiteralBranch(t *testing.T) {
	for _, in := range []string{"きつね", "キツネ"} {
		spec := mustParse(t, in, domain.Filters{}, 20)
		if len(spec.PrefixTerms) != 0 {
			t.Fatalf("%q: PrefixTerms = %v, want empty", in, spec.PrefixTerms)
		}
		assertStrings(t, "CJKLiterals/"+in, spec.CJKLiterals, []string{in})
	}
}

// TestParseMixedLatinAndCJK 混合查询按单元分别落桶：拉丁长词走前缀，CJK 走字面。
func TestParseMixedLatinAndCJK(t *testing.T) {
	spec := mustParse(t, "miku 小狐", domain.Filters{}, 20)
	assertStrings(t, "PrefixTerms", spec.PrefixTerms, []string{"miku"})
	assertStrings(t, "CJKLiterals", spec.CJKLiterals, []string{"小狐"})
}

// TestParseClassificationRules 覆盖「含 CJK 或长度 < 3 → 字面」这两条判定。
func TestParseClassificationRules(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantPre []string
		wantCJK []string
	}{
		{"latin_len1", "a", nil, []string{"a"}},
		{"latin_len2", "ab", nil, []string{"ab"}},
		{"latin_len3", "abc", []string{"abc"}, nil},
		{"latin_long", "miku", []string{"miku"}, nil},
		{"mixed_unit_with_cjk", "miku小狐", nil, []string{"miku小狐"}},
		{"cjk_len1", "狐", nil, []string{"狐"}},
		{"digits_len2", "12", nil, []string{"12"}},
		{"digits_long", "12345", []string{"12345"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := mustParse(t, tc.in, domain.Filters{}, 20)
			assertStrings(t, "PrefixTerms", spec.PrefixTerms, tc.wantPre)
			assertStrings(t, "CJKLiterals", spec.CJKLiterals, tc.wantCJK)
		})
	}
}

// TestParseCasefoldsAndDedupes 同一单元（大小写/全角变体）只出现一次，保持首次顺序。
func TestParseCasefoldsAndDedupes(t *testing.T) {
	spec := mustParse(t, "MIKU miku ＭＩＫＵ 小狐 小狐", domain.Filters{}, 20)
	assertStrings(t, "PrefixTerms", spec.PrefixTerms, []string{"miku"})
	assertStrings(t, "CJKLiterals", spec.CJKLiterals, []string{"小狐"})
}

func TestParseEmptyAndBlankQuery(t *testing.T) {
	for _, in := range []string{"", "   ", "\u3000\t"} {
		spec := mustParse(t, in, domain.Filters{Author: []domain.TagID{"t1"}}, 20)
		if len(spec.PrefixTerms) != 0 || len(spec.CJKLiterals) != 0 {
			t.Fatalf("%q: terms = %v / %v, want none", in, spec.PrefixTerms, spec.CJKLiterals)
		}
		assertStrings(t, "Filters.Author", idsToStrings(spec.Filters.Author), []string{"t1"})
	}
}

// TestParsePureSymbolsFallBackToLiteral 纯符号查询没有任何词单元，
// 必须退化为参数绑定的字面子串，绝不退化成「无条件全量」或空 FTS 语法。
func TestParsePureSymbolsFallBackToLiteral(t *testing.T) {
	cases := []struct{ in, want string }{
		{"***", "***"},
		{"!!!", "!!!"},
		{"---", "---"},
		{`"()"`, `"()"`},
		{"::", "::"},
	}
	for _, tc := range cases {
		spec := mustParse(t, tc.in, domain.Filters{}, 20)
		if len(spec.PrefixTerms) != 0 {
			t.Fatalf("%q: PrefixTerms = %v, want empty（符号不得进 FTS 语法）", tc.in, spec.PrefixTerms)
		}
		assertStrings(t, "CJKLiterals/"+tc.in, spec.CJKLiterals, []string{tc.want})
	}
}

// TestParseTreatsQuerySyntaxCharactersAsLiterals 是注入用例：
// `-` `*` `"` `(` `)` `:` 只能作为字面/分隔，产出的词单元必须满足 wordOnly。
func TestParseTreatsQuerySyntaxCharactersAsLiterals(t *testing.T) {
	cases := []struct {
		in      string
		wantPre []string
		wantCJK []string
	}{
		{`foo" OR bar*`, []string{"foo", "bar"}, []string{"or"}},
		{`-miku`, []string{"miku"}, nil},
		{`miku*`, []string{"miku"}, nil},
		{`*miku*`, []string{"miku"}, nil},
		{`(a):b`, nil, []string{"a", "b"}},
		{`"小狐"`, nil, []string{"小狐"}},
		{`a-b`, nil, []string{"a", "b"}},
		{`NEAR(miku fox)`, []string{"near", "miku", "fox"}, nil},
		{`title:小狐`, []string{"title"}, []string{"小狐"}},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			spec := mustParse(t, tc.in, domain.Filters{}, 20)
			assertStrings(t, "PrefixTerms", spec.PrefixTerms, tc.wantPre)
			assertStrings(t, "CJKLiterals", spec.CJKLiterals, tc.wantCJK)
			for _, term := range append(append([]string{}, spec.PrefixTerms...), spec.CJKLiterals...) {
				if !wordOnly.MatchString(term) {
					t.Fatalf("%q: 词单元 %q 含查询语法字符，会进入 FTS 语法", tc.in, term)
				}
			}
		})
	}
}

func TestParseRejectsTooLongQuery(t *testing.T) {
	if _, err := search.NewParser().Parse(strings.Repeat("あ", 201), domain.Filters{}, 20); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("201 字符: err = %v, want domain.ErrValidation", err)
	}
	if _, err := search.NewParser().Parse(strings.Repeat("a", 200), domain.Filters{}, 20); err != nil {
		t.Fatalf("200 字符应当被接受, got err = %v", err)
	}
}

func TestParseRejectsTooManyFilterValues(t *testing.T) {
	twenty := make([]domain.TagID, 0, 20)
	for i := 0; i < 20; i++ {
		twenty = append(twenty, domain.TagID("t"+string(rune('a'+i))))
	}
	if _, err := search.NewParser().Parse("miku", domain.Filters{Author: twenty}, 20); err != nil {
		t.Fatalf("20 个筛选值应当被接受, got err = %v", err)
	}
	twentyOne := append(append([]domain.TagID{}, twenty...), "extra")
	if _, err := search.NewParser().Parse("miku", domain.Filters{Author: twentyOne}, 20); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("21 个筛选值: err = %v, want domain.ErrValidation", err)
	}
	// 跨分面合计同样受限（20 + 1 = 21）。
	if _, err := search.NewParser().Parse("miku", domain.Filters{Author: twenty, Work: []domain.TagID{"w1"}}, 20); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("跨分面 21 个筛选值: err = %v, want domain.ErrValidation", err)
	}
}

func TestParseDedupesFilterValues(t *testing.T) {
	spec := mustParse(t, "miku", domain.Filters{Author: []domain.TagID{"a", "a", "b"}}, 20)
	assertStrings(t, "Filters.Author", idsToStrings(spec.Filters.Author), []string{"a", "b"})
}

func TestParsePreservesAllFacets(t *testing.T) {
	f := domain.Filters{
		Author:    []domain.TagID{"au"},
		Work:      []domain.TagID{"wo"},
		Character: []domain.TagID{"ch"},
		Rating:    []domain.TagID{"ra"},
		Custom:    []domain.TagID{"cu"},
	}
	spec := mustParse(t, "miku", f, 20)
	for _, typ := range domain.FacetTypes {
		got := idsToStrings(spec.Filters.ForType(typ))
		if len(got) != 1 {
			t.Fatalf("%s facet = %v, want 1 项", typ, got)
		}
	}
	if spec.After != nil {
		t.Fatalf("Parse 不得设置游标位置, got %+v", spec.After)
	}
}

func TestParseClampsLimit(t *testing.T) {
	cases := []struct{ in, want int }{
		{-5, search.DefaultLimit},
		{0, search.DefaultLimit},
		{1, 1},
		{20, 20},
		{search.MaxLimit, search.MaxLimit},
		{search.MaxLimit + 1, search.MaxLimit},
		{10000, search.MaxLimit},
	}
	for _, tc := range cases {
		spec := mustParse(t, "miku", domain.Filters{}, tc.in)
		if spec.Limit != tc.want {
			t.Fatalf("limit %d → %d, want %d", tc.in, spec.Limit, tc.want)
		}
	}
}

func assertStrings(t *testing.T, field string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", field, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", field, got, want)
		}
	}
}

func idsToStrings(ids []domain.TagID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}
