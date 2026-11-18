// Package search 实现检索词法、归一与游标。
//
// 本包只做纯函数式处理，不访问数据库：原始关键词由这里解析成词法单元，
// 持久层只消费解析结果并用参数绑定构造查询（设计稿 §4.1）。
package search

import (
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// foldCaser 是 Unicode 默认 casefold（不依赖 locale）。
var foldCaser = cases.Fold()

// Normalize 执行检索归一：NFKC → Unicode casefold → 空白折叠。
//
// 这是名称、关键词与检索键的唯一归一实现；改动会同时影响
// FilterHash，因此必须保持幂等（Normalize(Normalize(s)) == Normalize(s)）。
func Normalize(s string) string {
	if s == "" {
		return ""
	}
	s = norm.NFKC.String(s)
	s = foldCaser.String(s)
	return collapseSpace(s)
}

// SearchKey 生成检索键：名称保留原文，检索键走归一。
func SearchKey(name string) string { return Normalize(name) }

// collapseSpace 把任意连续空白（含全角空格）折叠为单个半角空格并去掉首尾空白。
func collapseSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			// 只有当已经写出内容时才登记一个待补空格，天然裁掉首尾空白。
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

// isWordRune 报告某个码点是否属于词单元。
//
// 与 SQLite FTS5 默认 unicode61 分词器一致：字母与数字是词字符，
// 组合符号（\p{M}）跟随基字符，其余（含 - * " ( ) : 与空白）都是分隔符。
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

// splitUnits 把归一后的查询切成词单元，丢弃所有标点与查询语法字符。
//
// 关键不变量：返回值中的每个单元只含 \p{L}/\p{N}/\p{M}，因此拼进
// FTS5 表达式时不可能被解释成 `-`（NOT）、`*`（前缀/通配）、
// `"`（词组）、`(` `)`（分组）或 `:`（列过滤）等语法。
func splitUnits(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if isWordRune(r) {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// isCJK 报告码点是否属于走字面子串分支的文字系统。
func isCJK(r rune) bool {
	switch {
	case unicode.Is(unicode.Han, r),
		unicode.Is(unicode.Hiragana, r),
		unicode.Is(unicode.Katakana, r),
		unicode.Is(unicode.Hangul, r),
		unicode.Is(unicode.Bopomofo, r):
		return true
	}
	return false
}

// hasCJK 报告单元是否含 CJK 文字系统字符。
func hasCJK(s string) bool {
	for _, r := range s {
		if isCJK(r) {
			return true
		}
	}
	return false
}
