package httpapi

import (
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// FuzzParseIfMatch 把 If-Match 头当成敌意输入：它由客户端任意构造。
//
// 断言的核心是**永不"解析失败就当没传"**：任何不合法输入都必须返回
// domain.ErrPreconditionFailed（412），绝不能返回 (0, nil) 让调用方静默覆盖。
func FuzzParseIfMatch(f *testing.F) {
	for _, seed := range []string{
		`"m-mdl-1-7"`, `"r-rev-1-3"`, `"p-tag-0"`, `W/"m-mdl-1-7"`, `m-mdl-1-7`,
		`"m-mdl-1-99999999999999999999"`, `"m--1"`, `"x-mdl-1-7"`, `""`, `"-"`,
		`"m-mdl-1--7"`, `"m-mdl-1-7 ",`, "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		version, err := parseIfMatch(in, etagModel, "mdl-1")
		if err != nil {
			if err != domain.ErrPreconditionFailed {
				t.Fatalf("parseIfMatch(%q) 的错误不是 PreconditionFailed: %v", in, err)
			}
			return
		}
		// 成功解析必须满足：版本非负，且原串确实是**这个前缀 + 这个 id + 这个版本**。
		if version < 0 {
			t.Fatalf("解析出负版本号：%q → %d", in, version)
		}
		if want := formatETag(etagModel, "mdl-1", version); want != in {
			t.Fatalf("解析成功后重建不回原串：%q → %q", in, want)
		}
	})
}
