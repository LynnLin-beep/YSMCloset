package filenametags

import (
	"testing"
)

// FuzzParseBuild 覆盖"文件名 ↔ 词元"往返的核心不变量：
//
//  1. Parse 永不 panic（输入是真实文件名，可能是非法 UTF-8 或超长）；
//  2. Parse 成功时，词元里**不含**分隔符（否则 Build 之后会被再 Parse 劈开——这正是
//     `black_rock` 那个自我复制污染循环的形状）；
//  3. Build→Parse→Build 幂等（第二次不再产生改动）。
func FuzzParseBuild(f *testing.F) {
	p := DefaultPolicy()
	for _, seed := range []string{
		"aa_bb.ysm", "aa__bb.ysm", "_aa_.ysm", "aa_bb", "模型_1.0.ysm",
		"black_rock.ysm", "a b_c.ysm", "aa.bb.cc.ysm", ".ysm", "aa.",
		"\xff\xfe.ysm", "aa_\xff.ysm", "ａａ＿ｂｂ.ysm", "aa_bb.zip",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		name, err := Parse(p, in)
		if err != nil {
			return // 非法名字由调用方报告，不算 bug
		}
		for _, stem := range name.Stems {
			if canon, convErr := TokenFromTagName(p, stem); convErr == nil {
				for _, r := range canon {
					if string(r) == p.Separator {
						t.Fatalf("词元规范形式里含分隔符 %q：%q → %q（会被再 Parse 劈开）", p.Separator, stem, canon)
					}
				}
			}
		}
		out, _, err := Build(p, name, nil)
		if err != nil {
			return
		}
		reparsed, err := Parse(p, out)
		if err != nil {
			t.Fatalf("Build 产出了 Parse 不认的名字：%q → %q: %v", in, out, err)
		}
		again, changed, err := Build(p, reparsed, nil)
		if err != nil {
			t.Fatalf("二次 Build 失败：%q → %q: %v", in, out, err)
		}
		if changed || again != out {
			t.Fatalf("Build→Parse→Build 不稳定：%q → %q → %q（changed=%v）", in, out, again, changed)
		}
	})
}
