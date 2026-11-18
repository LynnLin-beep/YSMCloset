// Package textnorm 提供全局唯一的检索归一实现。
//
// 归一顺序固定：NFKC → Unicode casefold → 空白折叠（设计稿 §4.1）。
// 检索键、标签规范名与 FilterHash 必须共用这一实现，否则会出现
// 「同一个词在不同入口不相等」的隐性缺陷。
package textnorm

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// foldCaser 是 Unicode 默认 casefold（不依赖 locale）。
var foldCaser = cases.Fold()

// Normalize 执行归一：NFKC → casefold → 空白折叠。
//
// 必须幂等：Normalize(Normalize(s)) == Normalize(s)。
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	s = norm.NFKC.String(s)
	s = foldCaser.String(s)
	return collapseSpace(s)
}

// collapseSpace 把任意连续空白（含全角空格）折叠为单个半角空格并去掉首尾空白。
func collapseSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			pendingSpace = b.Len() > 0
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return b.String()
}
