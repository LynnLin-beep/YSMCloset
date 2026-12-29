package filenametags

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ---------------------------------------------------------------- policy ---

func TestDefaultPolicy(t *testing.T) {
	p := DefaultPolicy()
	if p.Separator != "_" {
		t.Fatalf("separator: got %q want %q", p.Separator, "_")
	}
	if p.MaxTokenLen != 64 {
		t.Fatalf("max token len: got %d want 64", p.MaxTokenLen)
	}
	if p.MaxTokens != 16 {
		t.Fatalf("max tokens: got %d want 16", p.MaxTokens)
	}
	want := []domain.TagType{domain.TagCustom}
	if !reflect.DeepEqual(p.EnabledTypes, want) {
		t.Fatalf("enabled types: got %v want %v", p.EnabledTypes, want)
	}
	// 每次调用必须返回独立的切片：调用方改写它不能污染其它调用方。
	p.EnabledTypes[0] = domain.TagAuthor
	if got := DefaultPolicy().EnabledTypes[0]; got != domain.TagCustom {
		t.Fatalf("DefaultPolicy 返回了共享切片：got type %q", got)
	}
}

// ----------------------------------------------------------------- parse ---

func TestParseStemsAndExt(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		base  string
		stems []string
		ext   string
	}{
		// 用户例子：一个词一个词元。
		{"aa_bb.ysm", []string{"aa", "bb"}, ".ysm"},
		// 扩展名大小写原样保留。
		{"aa_bb.ZIP", []string{"aa", "bb"}, ".ZIP"},
		{"初音_未来.ysm", []string{"初音", "未来"}, ".ysm"},
		// 连续 / 首尾分隔符产生的空词元被丢弃。
		{"aa__bb_.ysm", []string{"aa", "bb"}, ".ysm"},
		{"_aa_.ysm", []string{"aa"}, ".ysm"},
		// 重复词元不折叠（Parse 不改写用户命名，去重只在 Build 追加时发生）。
		{"aa_aa.ysm", []string{"aa", "aa"}, ".ysm"},
		// 只有最后一个点之后是扩展名；前面的点保留在词元里。
		{"aa.bb.cc.ysm", []string{"aa.bb.cc"}, ".ysm"},
		// 扩展名后没有字符（"aa."）不算扩展名，点留在词元内。
		{"aa.", []string{"aa."}, ""},
		// 无扩展名（目录 / 没有点）：整串是词元。
		{"aa_bb", []string{"aa", "bb"}, ""},
		{"初音_未来", []string{"初音", "未来"}, ""},
		// 词元内部的空格保留（只 trim 两端）。
		{"初音 未来.ysm", []string{"初音 未来"}, ".ysm"},
		// 纯空白的词元 trim 后为空 → 丢弃。
		{"aa_ _bb.ysm", []string{"aa", "bb"}, ".ysm"},
		// 两端空白被 trim。
		{" aa .ysm", []string{"aa"}, ".ysm"},
		// 隐藏文件（以点开头）：按"最后一个点之后是扩展名"处理 → 没有词元。
		{".ysm", []string{}, ".ysm"},
		{".aa_bb", []string{}, ".aa_bb"},
		// 空名字：没有词元也没有扩展名。
		{"", []string{}, ""},
	}
	for _, c := range cases {
		got, err := Parse(p, c.base)
		if err != nil {
			t.Fatalf("Parse(%q) 意外失败: %v", c.base, err)
		}
		if !reflect.DeepEqual(got.Stems, c.stems) {
			t.Fatalf("Parse(%q).Stems: got %#v want %#v", c.base, got.Stems, c.stems)
		}
		if got.Ext != c.ext {
			t.Fatalf("Parse(%q).Ext: got %q want %q", c.base, got.Ext, c.ext)
		}
	}
}

func TestParseRejectsInvalidNames(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		name string
		base string
	}{
		{"正斜杠", "aa/bb.ysm"},
		{"反斜杠", `aa\bb.ysm`},
		{"仅目录部分含斜杠", "dir/aa_bb.ysm"},
		{"NUL 控制字符", "aa\x00bb.ysm"},
		{"BEL 控制字符", "aa\x07.ysm"},
		{"超长词元", strings.Repeat("a", 65) + ".ysm"},
		{"超长 CJK 词元（按字符计）", strings.Repeat("あ", 65) + ".ysm"},
	}
	for _, c := range cases {
		_, err := Parse(p, c.base)
		if err == nil {
			t.Fatalf("%s: Parse(%q) 应当失败", c.name, c.base)
		}
		if !isErr(err, ErrInvalidName) {
			t.Fatalf("%s: 期望 ErrInvalidName, got %v", c.name, err)
		}
	}
}

// 长度上限按"字符"而非字节计：64 个 CJK 字符是 192 字节，但仍然是合法词元。
func TestParseTokenLengthBoundary(t *testing.T) {
	p := DefaultPolicy()
	ok := strings.Repeat("あ", 64)
	got, err := Parse(p, ok+".ysm")
	if err != nil {
		t.Fatalf("64 字符词元应当合法: %v", err)
	}
	if len(got.Stems) != 1 || got.Stems[0] != ok {
		t.Fatalf("词元: got %#v", got.Stems)
	}
}

// 自定义上限必须生效。
func TestParseHonoursPolicyLimits(t *testing.T) {
	p := DefaultPolicy()
	p.MaxTokenLen = 4
	if _, err := Parse(p, "abcde.ysm"); !isErr(err, ErrInvalidName) {
		t.Fatalf("MaxTokenLen=4 时 5 字符词元应失败, got %v", err)
	}
	if _, err := Parse(p, "abcd.ysm"); err != nil {
		t.Fatalf("4 字符词元应合法: %v", err)
	}
}

// ----------------------------------------------------------------- build ---

// mustParse 在测试里构造 Name（解析失败即 Fatal）。
func mustParse(t *testing.T, base string) Name {
	t.Helper()
	n, err := Parse(DefaultPolicy(), base)
	if err != nil {
		t.Fatalf("解析 %q 失败: %v", base, err)
	}
	return n
}

func TestBuildAppendsInCanonicalOrder(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		base    string
		add     []string
		want    string
		changed bool
	}{
		// 用户例子：aa_bb.ysm + cc → aa_bb_cc.ysm
		{"aa_bb.ysm", []string{"cc"}, "aa_bb_cc.ysm", true},
		// 已存在的词元不再追加（"文件名里的词 → 标签"回路不会抖）。
		{"aa_aa.ysm", []string{"aa"}, "aa_aa.ysm", false}, // 重复词元保持原样，不被折叠
		{"aa_bb.ysm", []string{"aa"}, "aa_bb.ysm", false},
		{"aa_bb.ysm", []string{"bb", "aa"}, "aa_bb.ysm", false},
		// 多个新词元按规范名升序追加，与入参顺序无关。
		{"aa_bb.ysm", []string{"cc", "dd"}, "aa_bb_cc_dd.ysm", true},
		{"aa_bb.ysm", []string{"dd", "cc"}, "aa_bb_cc_dd.ysm", true},
		// 原有顺序必须保留（不排序已有词元）。
		{"bb_aa.ysm", []string{"cc"}, "bb_aa_cc.ysm", true},
		// 目录/无扩展名时没有 Ext。
		{"aa_bb", []string{"cc"}, "aa_bb_cc", true},
		{"初音_未来.ysm", []string{"初音"}, "初音_未来.ysm", false},
		// 大小写/全半角等价 → 视为同一个词元，不改名。
		{"AA.ysm", []string{"aa"}, "AA.ysm", false},
		{"aa.ysm", []string{"ＡＡ"}, "aa.ysm", false},
		// 空 add / nil add。
		{"aa_bb.ysm", nil, "aa_bb.ysm", false},
		{"aa_bb.ysm", []string{}, "aa_bb.ysm", false},
		// add 内部重复只追加一次。
		{"aa.ysm", []string{"cc", "CC"}, "aa_cc.ysm", true},
		// 追加的词元用规范形式（小写/NFKC），保证第二次运行稳定。
		{"aa.ysm", []string{"CC"}, "aa_cc.ysm", true},
		// "初音 未来" 与 "初音-未来" 是同一个词元（空白 → '-'）。
		{"初音 未来.ysm", []string{"初音-未来"}, "初音 未来.ysm", false},
	}
	for _, c := range cases {
		got, changed, err := Build(p, mustParse(t, c.base), c.add)
		if err != nil {
			t.Fatalf("Build(%q, %v) 意外失败: %v", c.base, c.add, err)
		}
		if got != c.want || changed != c.changed {
			t.Fatalf("Build(%q, %v): got (%q, %v) want (%q, %v)",
				c.base, c.add, got, changed, c.want, c.changed)
		}
	}
}

func TestBuildIsIdempotent(t *testing.T) {
	p := DefaultPolicy()
	for _, base := range []string{"aa_bb.ysm", "bb_aa.ysm", "aa_bb", "aa.bb.cc.ysm", "初音_未来.ysm"} {
		first, changed, err := Build(p, mustParse(t, base), []string{"cc", "dd"})
		if err != nil {
			t.Fatalf("第一次 Build(%q) 失败: %v", base, err)
		}
		if !changed {
			t.Fatalf("第一次 Build(%q) 应当报 changed", base)
		}
		secondName, err := Parse(p, first)
		if err != nil {
			t.Fatalf("重新解析 %q 失败: %v", first, err)
		}
		second, changed2, err := Build(p, secondName, []string{"cc", "dd"})
		if err != nil {
			t.Fatalf("第二次 Build(%q) 失败: %v", first, err)
		}
		if changed2 {
			t.Fatalf("第二次 Build 不应当再改名: %q → %q", first, second)
		}
		if second != first {
			t.Fatalf("第二次 Build 改了名字: %q → %q", first, second)
		}
		if !reflect.DeepEqual(secondName.Stems, mustParse(t, first).Stems) {
			t.Fatalf("Build→Parse 词元集合不稳定: %#v", secondName.Stems)
		}
	}
}

func TestBuildTooManyTokens(t *testing.T) {
	p := DefaultPolicy()
	name := Name{Stems: []string{
		"t01", "t02", "t03", "t04", "t05", "t06", "t07", "t08",
		"t09", "t10", "t11", "t12", "t13", "t14", "t15", "t16",
	}, Ext: ".ysm"} // 正好到上限 16
	if _, _, err := Build(p, name, nil); err != nil {
		t.Fatalf("16 个词元应当合法: %v", err)
	}
	_, _, err := Build(p, name, []string{"t17"})
	if !isErr(err, ErrTooManyTokens) {
		t.Fatalf("第 17 个词元应当返回 ErrTooManyTokens, got %v", err)
	}
	// 已存在的词元不计入新增，不该触发上限。
	if _, _, err := Build(p, name, []string{"t01"}); err != nil {
		t.Fatalf("重复词元不应触发上限: %v", err)
	}
}

// 不合规的 add 项"不参与同步"（ADR §3），不报错、不写进文件名。
func TestBuildSkipsInvalidAdditions(t *testing.T) {
	p := DefaultPolicy()
	got, changed, err := Build(p, mustParse(t, "aa_bb.ysm"), []string{
		"", "   ", "cc/dd", `cc\dd`, "cc\x00dd", strings.Repeat("x", 65),
	})
	if err != nil {
		t.Fatalf("不合规词元不应当报错: %v", err)
	}
	if got != "aa_bb.ysm" || changed {
		t.Fatalf("不合规词元被写进了文件名: (%q, %v)", got, changed)
	}
}

// 调用方手工构造的 Stems 若含非法词元，Build 必须拒绝（否则会写出非法文件名）。
func TestBuildRejectsInvalidStems(t *testing.T) {
	p := DefaultPolicy()
	cases := [][]string{
		{"aa/bb"},
		{`aa\bb`},
		{"aa\x07bb"},
		{"", "aa"},
		{strings.Repeat("あ", 65)},
	}
	for _, stems := range cases {
		if _, _, err := Build(p, Name{Stems: stems, Ext: ".ysm"}, nil); !isErr(err, ErrInvalidName) {
			t.Fatalf("Stems=%#v 应当返回 ErrInvalidName, got %v", stems, err)
		}
	}
}

// ------------------------------------------------- token <-> tag names ---

func TestTokenFromTagName(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct{ tagName, want string }{
		{"初音 未来", "初音-未来"},
		{"初音　未来", "初音-未来"},       // 全角空格
		{"  初音   未来  ", "初音-未来"}, // 首尾空白 + 连续空白
		{"AA", "aa"},             // casefold
		{"ＭＩＫＵ", "miku"},         // NFKC 全角
		{"a-b", "a-b"},           // 已经是词元形式：幂等
		{"a_b", "a-b"},           // 分隔符被归一成 '-'：否则写进文件名后会被 Parse 劈成两个词元
		{"aa.bb", "aa.bb"},       // 点不是分隔符，保留
	}
	for _, c := range cases {
		got, err := TokenFromTagName(p, c.tagName)
		if err != nil {
			t.Fatalf("TokenFromTagName(%q) 意外失败: %v", c.tagName, err)
		}
		if got != c.want {
			t.Fatalf("TokenFromTagName(%q): got %q want %q", c.tagName, got, c.want)
		}
	}
	// 幂等：token → 再归一还是它自己。
	for _, c := range cases {
		once, _ := TokenFromTagName(p, c.tagName)
		twice, err := TokenFromTagName(p, once)
		if err != nil || once != twice {
			t.Fatalf("TokenFromTagName 不幂等: %q → %q → %q (%v)", c.tagName, once, twice, err)
		}
	}
}

func TestTokenFromTagNameRejectsInvalid(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		why     string
		tagName string
	}{
		{"空串", ""},
		{"纯空白", "   "},
		{"全角空白", "　"},
		{"正斜杠", "a/b"},
		{"反斜杠", `a\b`},
		{"控制字符", "a\x00b"},
		{"超长", strings.Repeat("あ", 65)},
	}
	for _, c := range cases {
		if got, err := TokenFromTagName(p, c.tagName); !isErr(err, ErrInvalidName) {
			t.Fatalf("%s: TokenFromTagName(%q) 应返回 ErrInvalidName, got (%q, %v)",
				c.why, c.tagName, got, err)
		}
	}
}

func TestTokenEqual(t *testing.T) {
	p := DefaultPolicy()
	same := [][2]string{
		{"AA", "aa"},
		{"ＡＡ", "aa"},
		{" aa ", "aa"},
		{"初音 未来", "初音-未来"},
		{"初音　未来", "初音 未来"},
	}
	for _, c := range same {
		if !TokenEqual(p, c[0], c[1]) {
			t.Fatalf("TokenEqual(%q, %q) 应为 true", c[0], c[1])
		}
		if !TokenEqual(p, c[1], c[0]) {
			t.Fatalf("TokenEqual 不对称: (%q, %q)", c[1], c[0])
		}
	}
	diff := [][2]string{
		{"aa", "bb"},
		{"aa", "aa bb"},
		{"", ""},   // 空词元之间不算等价（没有可比较的内容）
		{"  ", ""}, // 归一后都为空
	}
	for _, c := range diff {
		if TokenEqual(p, c[0], c[1]) {
			t.Fatalf("TokenEqual(%q, %q) 应为 false", c[0], c[1])
		}
	}
}

// ------------------------------------------------------ desired / missing ---

func customTag(name string) domain.Tag {
	return domain.Tag{Type: domain.TagCustom, Name: name, Canonical: name}
}

func TestDesiredTokensOnlyCustom(t *testing.T) {
	p := DefaultPolicy()
	tags := []domain.Tag{
		customTag("bb"),
		{Type: domain.TagAuthor, Name: "author-x"},
		customTag("aa"),
		{Type: domain.TagWork, Name: "work-x"},
		{Type: domain.TagRating, Name: "r18"},
		{Type: domain.TagCharacter, Name: "char-x"},
	}
	got := DesiredTokens(p, tags)
	want := []string{"aa", "bb"} // 只取 custom，按规范名升序
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DesiredTokens: got %#v want %#v", got, want)
	}
}

func TestDesiredTokensNormalizesDedupesAndSorts(t *testing.T) {
	p := DefaultPolicy()
	tags := []domain.Tag{
		customTag("CC"),
		customTag("aa"),
		customTag("ＡＡ"),                    // 与 aa 等价
		customTag("cc"),                    // 与 CC 等价
		customTag("初音 未来"),                 // 空白 → '-'
		customTag(""),                      // 归一后为空 → 跳过
		customTag("   "),                   // 同上
		customTag(strings.Repeat("x", 65)), // 超长 → 跳过（无法写进文件名）
	}
	got := DesiredTokens(p, tags)
	want := []string{"aa", "cc", "初音-未来"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DesiredTokens: got %#v want %#v", got, want)
	}
}

func TestDesiredTokensEmpty(t *testing.T) {
	p := DefaultPolicy()
	if got := DesiredTokens(p, nil); len(got) != 0 {
		t.Fatalf("nil tags 应为空: %#v", got)
	}
	// 显式清空 EnabledTypes = 关闭同步。
	off := p
	off.EnabledTypes = []domain.TagType{}
	if got := DesiredTokens(off, []domain.Tag{customTag("aa")}); len(got) != 0 {
		t.Fatalf("EnabledTypes 为空时应不同步任何标签: %#v", got)
	}
	// 换成 author：仍然生效（Policy 是一处可改的开关）。
	authorOnly := p
	authorOnly.EnabledTypes = []domain.TagType{domain.TagAuthor}
	got := DesiredTokens(authorOnly, []domain.Tag{
		customTag("aa"),
		{Type: domain.TagAuthor, Name: "bb"},
	})
	if !reflect.DeepEqual(got, []string{"bb"}) {
		t.Fatalf("EnabledTypes=[author]: got %#v", got)
	}
}

func TestMissingTags(t *testing.T) {
	p := DefaultPolicy()
	// 文件名有 aa，标签有 aa/bb → 只缺 bb。
	got := MissingTags(p, mustParse(t, "aa.ysm"), []domain.Tag{customTag("aa"), customTag("bb")})
	if !reflect.DeepEqual(got, []string{"bb"}) {
		t.Fatalf("MissingTags: got %#v want [bb]", got)
	}

	// 比较走归一：AA 已满足 aa；顺序稳定（规范名升序）；非 custom 不参与。
	got = MissingTags(p, mustParse(t, "AA.ysm"), []domain.Tag{
		customTag("aa"),
		customTag("dd"),
		customTag("cc"),
		customTag("CC"),
		{Type: domain.TagAuthor, Name: "author-x"},
	})
	if !reflect.DeepEqual(got, []string{"cc", "dd"}) {
		t.Fatalf("MissingTags: got %#v want [cc dd]", got)
	}

	// 零词元的文件名：所有 custom 标签都缺。
	got = MissingTags(p, mustParse(t, ".ysm"), []domain.Tag{customTag("aa")})
	if !reflect.DeepEqual(got, []string{"aa"}) {
		t.Fatalf("零词元文件名: got %#v want [aa]", got)
	}

	// 全部命中 → 空结果。
	got = MissingTags(p, mustParse(t, "aa_bb.ysm"), []domain.Tag{customTag("aa"), customTag("bb")})
	if len(got) != 0 {
		t.Fatalf("全部命中时应为空: %#v", got)
	}
}

// ------------------------------------------------------------ 幂等性质 ---

// 对任意 Parse 结果，Build 之后再 Parse，归一后的词元集合必须不变
// （且等于原词元集合 ∪ 被接受的新增词元）。
func TestBuildParseIdempotentTable(t *testing.T) {
	p := DefaultPolicy()
	adds := [][]string{
		nil,
		{"cc"},
		{"dd", "cc"},
		{"AA"},
		{"初音-未来"},
		{"aa", "bb", "cc", "dd", "ee"},
		{"cc", "cc"}, // 重复
	}
	names := []string{
		"aa_bb.ysm",
		"bb_aa.ysm",
		"aa_bb",
		"aa.bb.cc.ysm",
		"初音_未来.ysm",
		"初音 未来.ysm",
		"aa__bb_.ysm",
		"aa_bb.ZIP",
		".ysm",
		"aa_bb_dir.name",
	}
	for _, base := range names {
		name, err := Parse(p, base)
		if err != nil {
			t.Fatalf("Parse(%q) 失败: %v", base, err)
		}
		before := canonSet(name.Stems)
		for _, add := range adds {
			out, _, err := Build(p, name, add)
			if err != nil {
				t.Fatalf("Build(%q, %v) 失败: %v", base, add, err)
			}
			reparsed, err := Parse(p, out)
			if err != nil {
				t.Fatalf("重新 Parse(%q) 失败: %v", out, err)
			}
			if reparsed.Ext != name.Ext {
				t.Fatalf("%q: 扩展名被改坏 %q → %q", base, name.Ext, reparsed.Ext)
			}
			after := canonSet(reparsed.Stems)
			for _, tok := range before {
				if !containsStr(after, tok) {
					t.Fatalf("%q + %v = %q: 丢了原有词元 %q（%v → %v）",
						base, add, out, tok, before, after)
				}
			}
			// 再 Build 一次必须 changed=false（无抖动）。
			if again, changed, err := Build(p, reparsed, add); err != nil || changed || again != out {
				t.Fatalf("%q + %v: 二次 Build 不幂等 (%q, %v, %v)", base, add, again, changed, err)
			}
		}
	}
}

func canonSet(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if c := tokenCanon(DefaultPolicy().Separator, t); c != "" {
			out = append(out, c)
		}
	}
	return out
}

func containsStr(hay []string, needle string) bool {
	for _, s := range hay {
		if s == needle {
			return true
		}
	}
	return false
}

func isErr(err, target error) bool {
	for e := err; e != nil; {
		if e == target {
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// TestSeparatorIsNormalizedOutOfTokens 钉住"标签名里的分隔符不会把词元劈成两半"。
//
// 事故形状：标签 `black_rock` 原样写进文件名 → 下次 Parse 按 `_` 切成 `black` + `rock`
// 两个词元 → 同步**再建出两个标签**、名字变成 `black_black_rock_rock`。这是一个自我
// 复制的污染循环，而且报告项仍是 TAGGED/RENAMED（看不出异常）。
//
// 现行规则：规范形式把分隔符也换成 '-'，所以 `black_rock` 是**一个**词元 `black-rock`，
// `Parse(Build(x))` 稳定。
func TestSeparatorIsNormalizedOutOfTokens(t *testing.T) {
	p := DefaultPolicy()

	tok, err := TokenFromTagName(p, "black_rock")
	if err != nil {
		t.Fatalf("TokenFromTagName: %v", err)
	}
	if tok != "black-rock" {
		t.Fatalf("token = %q, want black-rock（分隔符必须被归一掉，否则会被 Parse 劈开）", tok)
	}

	// 往返稳定：写出文件名，再解析，词元集合必须与写之前一致。
	name, err := Parse(p, "aa_bb.ysm")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	out, changed, err := Build(p, name, []string{"black_rock"})
	if err != nil || !changed {
		t.Fatalf("Build: out=%q changed=%v err=%v", out, changed, err)
	}
	reparsed, err := Parse(p, out)
	if err != nil {
		t.Fatalf("re-Parse(%q): %v", out, err)
	}
	if got := reparsed.Stems; len(got) != 3 || got[0] != "aa" || got[1] != "bb" || got[2] != "black-rock" {
		t.Fatalf("往返后词元 = %v, want [aa bb black-rock]", got)
	}
	// 再 Build 一次必须"无改动"（幂等），否则同步每次都会改写文件名。
	again, changedAgain, err := Build(p, reparsed, []string{"black_rock"})
	if err != nil {
		t.Fatalf("Build again: %v", err)
	}
	if changedAgain || again != out {
		t.Fatalf("Build→Parse→Build 不稳定：%q → %q（changed=%v）", out, again, changedAgain)
	}
}

// TestTokenEqualIgnoresSeparator 确认比较口径与写入口径一致（否则"已有该词元"永远判不相等，
// 每次同步都以为缺词元、反复追加）。
func TestTokenEqualIgnoresSeparator(t *testing.T) {
	p := DefaultPolicy()
	if !TokenEqual(p, "black_rock", "black-rock") {
		t.Fatal("black_rock 与 black-rock 必须等价（同一个词元的两种写法）")
	}
	if TokenEqual(p, "black", "black-rock") {
		t.Fatal("black 与 black-rock 不该等价")
	}
}

// TestParseRejectsInvalidUTF8 钉住"非法 UTF-8 文件名直接判为非法"。
//
// 词元会被写进文件名与标签表（utf8mb4 表示不了非法字节），而 tokenCanon 的逐 rune
// 归一又会把非法字节折成 U+FFFD —— 不同的名字因此可能折成同一个词元、互相覆盖。
func TestParseRejectsInvalidUTF8(t *testing.T) {
	p := DefaultPolicy()
	bad := string([]byte{0xb3, 0xf5, 0xd2, 0xf4}) + "_1.0.ysm"
	if _, err := Parse(p, bad); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("Parse(非法 UTF-8) err = %v, want ErrInvalidName", err)
	}
	if _, err := TokenFromTagName(p, bad); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("TokenFromTagName(非法 UTF-8) err = %v, want ErrInvalidName", err)
	}
}
