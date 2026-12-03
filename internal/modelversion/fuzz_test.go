package modelversion

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzParse 覆盖版本解析的三条不变量：
//
//  1. 永不 panic（输入来自文件系统：非法 UTF-8、超长、控制字符都会有）；
//  2. 宁可**不**分组也不误分组：非法 UTF-8 一律没有组键（否则 widthNormalize 把非法字节
//     折成 U+FFFD，不同的 GBK 名字会折成同一个组键，被并成"同一模型的两个版本"）；
//  3. 分解可复现：`Parse(p, Title + sep + VersionLabel)` 必须得到同一对 (Title, Label)。
//
// 关于 3：Parse 只剥**一个**末尾版本词元，所以 `Parse(Title)` 可能再识别出一层
// （`"0 v0 v0"` → Title `"0 v0"` → 再解析又得到 `v0`）。这不是 bug，而是"名字里的版本
// 词元只取最后一个"的有意口径；真正需要稳定的是"剥完之后能把同一个名字拼回去"，
// 也就是 filename-sync 重建文件名的路径（`desiredWithVersion` 正是这么做的）。
func FuzzParse(f *testing.F) {
	p := DefaultPolicy()
	for _, seed := range []string{
		"模型_1.0.ysm", "模型 1.9", "模型-1.10", "MODEL_v2", "初音　１.０", "_1.0",
		"1.0", "模型__1.0", "模型_1.0_extra", "模型_999999999999999999.0",
		"模型_1", "模型_.", "模型_1.", "模型_1..0", "\xff\xfe_1.0", "模型_0.0",
		"模型_1.0.0.0", "模型_v1.0.0", strings.Repeat("长", 300) + "_1.0",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got := Parse(p, in)
		if got.HasVersion {
			if got.VersionLabel == "" {
				t.Fatalf("HasVersion 为真但 VersionLabel 为空：%q → %+v", in, got)
			}
			if got.VersionSort < 0 {
				t.Fatalf("VersionSort 为负：%q → %+v", in, got)
			}
		}
		// 非法 UTF-8：既不能有版本，也不能有组键。
		if !utf8.ValidString(in) && (got.HasVersion || got.GroupKey != "") {
			t.Fatalf("非法 UTF-8 名字产生了分组凭据：%q → %+v", in, got)
		}
		// 分解可复现：拼回去再解析，必须得到同一对 (Title, Label)。
		if got.HasVersion {
			rebuilt := got.Title + "_" + got.VersionLabel
			again := Parse(p, rebuilt)
			if !again.HasVersion || again.Title != got.Title || again.VersionLabel != got.VersionLabel {
				t.Fatalf("分解不可复现：%q → (Title=%q, Label=%q)；拼回 %q 得到 %+v",
					in, got.Title, got.VersionLabel, rebuilt, again)
			}
		}
	})
}
