package search

import (
	"errors"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// FuzzParserParse 把检索语法当成敌意输入（`q` 直接来自 URL）。
//
// 断言：永不 panic；错误一律是带字段名的校验错误（`domain.ValidationError`），
// 不是裸错误——handler 靠它回 422 并指出是哪个字段；游标模式下产出的位置必须自洽。
// asValidation 是 errors.As 的一行包装（保持 fuzz 体可读）。
func asValidation(err error, target **domain.ValidationError) bool {
	return errors.As(err, target)
}

func FuzzParserParse(f *testing.F) {
	for _, seed := range []string{
		"", "miku", `"初音 未来"`, "a OR b", "author:miku", "-tag", "+x", "a AND (b OR c)",
		"*", "?", "\\", `""`, "  ", "a\x00b", strings.Repeat("长", MaxQueryRunes+1),
		"tag:初音 future", "((", "))", "a OR", "OR a", "NOT", "- ", `"unclosed`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, q string) {
		p := NewParser()
		spec, err := p.Parse(q, domain.Filters{}, 24)
		if err != nil {
			var validation *domain.ValidationError
			if !asValidation(err, &validation) {
				t.Fatalf("Parse(%q) 的错误不是校验错误（handler 会把它当 500）: %v", q, err)
			}
			return
		}
		// 成功时必须给出一致的规格：limit 原样；解析出的词元不能含空白、不能为空串
		// （空词元会让 SQL 前缀匹配退化成"匹配一切"）。
		if spec.Limit != 24 {
			t.Fatalf("Parse(%q) limit=%d", q, spec.Limit)
		}
		for _, term := range spec.PrefixTerms {
			if term == "" || strings.TrimSpace(term) != term {
				t.Fatalf("Parse(%q) 产出了空/带空白的词元 %q", q, term)
			}
		}
		for _, lit := range spec.CJKLiterals {
			if lit == "" || strings.TrimSpace(lit) != lit {
				t.Fatalf("Parse(%q) 产出了空/带空白的 CJK 字面 %q", q, lit)
			}
		}
	})
}
