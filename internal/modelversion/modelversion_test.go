package modelversion

import (
	"strings"
	"testing"
)

func TestParseRecognizesExplicitVersions(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		name    string
		base    string
		title   string
		label   string
		sortKey int64
		has     bool
	}{
		// sortKey 期望值 = major*1e12 + minor*1e6 + patch（段宽 1e6，见 SortKey 注释）。
		{"显式两位版本+扩展名", "初音_未来_1.0.ysm", "初音_未来", "1.0", 1_000_000_000_000, true},
		{"小数位按数值比较", "初音_未来_1.10.ysm", "初音_未来", "1.10", 1_000_010_000_000, true},
		{"另一位小数", "初音_未来_1.9.zip", "初音_未来", "1.9", 1_000_009_000_000, true},
		{"v 前缀单段", "Miku_v2", "Miku", "v2", 2_000_000_000_000, true},
		{"ver 前缀三段", "Miku_VER3.1.4", "Miku", "VER3.1.4", 3_000_001_000_004, true},
		{"空格分隔", "模型 2.10", "模型", "2.10", 2_000_010_000_000, true},
		{"纯整数编号不算版本", "初音_未来 002", "初音_未来 002", "", 0, false},
		{"无版本词元", "初音未来", "初音未来", "", 0, false},
		{"整名即版本", "1.0.ysm", "1.0", "", 0, false}, // 整名即版本 → 不分组（见 ledger 冲突①）
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Parse(p, c.base)
			if got.Title != c.title || got.VersionLabel != c.label || got.VersionSort != c.sortKey || got.HasVersion != c.has {
				t.Fatalf("Parse(%q) = %+v, want title=%q label=%q sort=%d has=%v", c.base, got, c.title, c.label, c.sortKey, c.has)
			}
		})
	}
}

func TestParseNormalizesGroupKey(t *testing.T) {
	p := DefaultPolicy()
	a := Parse(p, "初音 未来_1.0.ysm")
	b := Parse(p, "初音_未来 1.0.ysm")
	if a.GroupKey != b.GroupKey {
		t.Fatalf("group keys differ: %q vs %q", a.GroupKey, b.GroupKey)
	}
	if a.GroupKey == "" {
		t.Fatal("group key must not be empty")
	}
}

func TestSortKeyOrdersNumerically(t *testing.T) {
	if SortKey([]int{1, 10}) <= SortKey([]int{1, 9}) {
		t.Fatal("1.10 must sort after 1.9")
	}
	if SortKey(nil) != 0 {
		t.Fatal("no version must be 0")
	}
}

func TestParseRejectsTrailingJunk(t *testing.T) {
	p := DefaultPolicy()
	if got := Parse(p, "模型_1.0_beta"); got.HasVersion {
		t.Fatalf("1.0_beta must not be a version: %+v", got)
	}
	if got := Parse(p, "模型_default"); got.HasVersion {
		t.Fatalf("default must not be a version: %+v", got)
	}
}

// 空标题守卫：名称以分隔符开头（"_1.0"、"-v2"）时，剥掉版本词元会得到空标题，
// 归一后的组键也是空的；空组键会让所有这类文件被并进同一个组（且组标题为空）。
// 因此这类名称按普通名称处理，宁可少分组也不能造出空组键。
func TestParseNeverProducesEmptyTitle(t *testing.T) {
	p := DefaultPolicy()
	for _, base := range []string{"_1.0.ysm", "-v2", " 2.10", "__"} {
		t.Run(base, func(t *testing.T) {
			got := Parse(p, base)
			if got.HasVersion {
				t.Fatalf("Parse(%q) 不应识别为版本：%+v", base, got)
			}
			if got.Title == "" || got.GroupKey == "" {
				t.Fatalf("Parse(%q) 产生空标题或空组键：%+v", base, got)
			}
		})
	}
}

// 分隔符只认一套定义：_ - 空格 与制表符等价（素材里偶见 tab 分隔的导出名）。
// 若识别与归一对分隔符的认定不一致，"模型\t1.0" 会被归一成 "模型_1.0" 却不算版本。
func TestParseTreatsTabAsSeparator(t *testing.T) {
	got := Parse(DefaultPolicy(), "模型\t1.0")
	if !got.HasVersion || got.Title != "模型" || got.VersionLabel != "1.0" {
		t.Fatalf("tab 分隔应识别为版本：%+v", got)
	}
}

// I1：全角空格（U+3000）与全角 ASCII（U+FF01–U+FF5E）必须先折成 ASCII 再解析。
//
// 导出工具经常把 "模型 1.0" 写成 "模型　1.0"（U+3000）：不做宽度归一，
// 同一个模型会因为一个空格宽度不同而被拆成两个组（Parse 返回 HasVersion=false，
// 组键变成 "模型_1.0"）。全角数字 １.０ 同理。
//
// 宽度归一必须自己做，不能用 textnorm.Normalize——它会 casefold，
// 标题就丢大小写（"Ｍｉｋｕ" 会变成 "miku" 而不是 "Miku"）。
func TestParseNormalizesWidth(t *testing.T) {
	p := DefaultPolicy()
	ascii := Parse(p, "模型 1.0")

	cases := []struct {
		name  string
		base  string
		title string
		label string
	}{
		// \u3000 = 全角空格
		{"全角空格分隔", "模型\u30001.0", "模型", "1.0"},
		// \uFF11\uFF0E\uFF10 = 全角 "1.0"（含全角句点 U+FF0E）
		{"全角数字与句点", "模型_\uFF11\uFF0E\uFF10", "模型", "1.0"},
		{"全角字母保留大小写", "Ｍｉｋｕ_v2", "Miku", "v2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Parse(p, c.base)
			if !got.HasVersion {
				t.Fatalf("Parse(%q) 应识别为版本：%+v", c.base, got)
			}
			if got.Title != c.title || got.VersionLabel != c.label {
				t.Fatalf("Parse(%q) = %+v, want title=%q label=%q", c.base, got, c.title, c.label)
			}
		})
	}

	if got := Parse(p, "模型\u30001.0"); got.GroupKey != ascii.GroupKey {
		t.Fatalf("全角空格版本与半角版本必须同组：%q vs %q", got.GroupKey, ascii.GroupKey)
	}
}

// I2：标题必须裁掉尾部**所有**分隔符，而不只是最后一个。
// "模型 -1.0" 与 "模型_ 1.0" 的分隔符是连续的，只裁一个会把另一个留在标题里，
// 用户会在列表里看到 "模型 " / "模型_" 这种带尾随符号的标题。
func TestParseTitleHasNoTrailingSeparator(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		base  string
		label string
	}{
		{"模型 -1.0", "1.0"},
		{"模型_ 1.0", "1.0"},
		{"模型-  1.0", "1.0"},
		{"模型_-\t1.0", "1.0"},
	}
	for _, c := range cases {
		t.Run(c.base, func(t *testing.T) {
			got := Parse(p, c.base)
			if !got.HasVersion || got.VersionLabel != c.label {
				t.Fatalf("Parse(%q) 应识别为版本 %q：%+v", c.base, c.label, got)
			}
			if got.Title != "模型" || got.GroupKey != "模型" {
				t.Fatalf("Parse(%q) 标题残留分隔符：title=%q groupKey=%q", c.base, got.Title, got.GroupKey)
			}
			if strings.TrimRightFunc(got.Title, isSeparator) != got.Title {
				t.Fatalf("Parse(%q) 标题仍以分隔符结尾：%q", c.base, got.Title)
			}
		})
	}
}

// NormalizeTitle 的三件事：连续分隔符折叠成单个 "_"、首尾分隔符裁掉、大小写折叠。
// 大小写折叠只影响组键，不影响 Title（Title 保留原文大小写）。
func TestNormalizeTitle(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"初音  未来", "初音_未来"},       // 连续空格
		{"初音__未来", "初音_未来"},       // 连续下划线
		{"初音 - \t未来", "初音_未来"},    // 混合分隔符
		{"- 初音 -- 未来 -", "初音_未来"}, // 首尾都要裁
		{"__初音未来__", "初音未来"},      // 首尾下划线
		{"Miku", "miku"},          // casefold
		{"ＭＩＫＵ", "miku"},          // 全角 + casefold（textnorm 的 NFKC）
		{"", ""},                  // 空串
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			if got := NormalizeTitle(c.in); got != c.want {
				t.Fatalf("NormalizeTitle(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// MaxLabelLen 必须是生效的边界，而且是策略可调的：
// 16 字符的版本词元认得，17 字符不认（长度上限先于数字解析生效，与段数/位数无关）。
func TestMaxLabelLenBoundary(t *testing.T) {
	p := DefaultPolicy()
	if p.MaxLabelLen != 16 {
		t.Fatalf("默认 MaxLabelLen 变了：%d", p.MaxLabelLen)
	}
	// 6+1+5+1+3 = 16 个字符，恰好等于上限。
	if got := Parse(p, "模型_123456.12345.123"); !got.HasVersion || got.VersionLabel != "123456.12345.123" {
		t.Fatalf("恰好 16 字符的标签应被识别：%+v", got)
	}
	// 6+1+6+1+3 = 17 个字符：段数与每段位数都合法，只有长度越界，必须拒绝。
	over := "模型_123456.123456.123"
	if got := Parse(p, over); got.HasVersion {
		t.Fatalf("17 字符的标签不应被识别：%+v", got)
	}
	// 同一条标签在更宽松的策略下应被接受，证明边界来自 Policy 而不是硬编码。
	if got := Parse(Policy{MaxLabelLen: 17}, over); !got.HasVersion {
		t.Fatalf("MaxLabelLen=17 时应接受 17 字符标签：%+v", got)
	}
}

// 扩展名按允许清单剥离：大小写不敏感；清单外扩展留在名称里（ruling ② 的可预期代价）。
func TestStripExtUsesAllowlist(t *testing.T) {
	p := DefaultPolicy()
	if got := Parse(p, "Miku_1.0.ZIP"); !got.HasVersion || got.Title != "Miku" {
		t.Fatalf("大写扩展名应被剥离：%+v", got)
	}
	if got := Parse(p, "模型_1.0.tar"); got.HasVersion || got.Title != "模型_1.0.tar" {
		t.Fatalf("清单外扩展名应留在名称里：%+v", got)
	}
	if got := Parse(p, "模型_1.0.bbmodel"); got.VersionLabel != "1.0" || got.Title != "模型" {
		t.Fatalf("带点的长扩展名应被整体剥离：%+v", got)
	}
}

// 段数不足按 0 补齐：2 与 2.0.0 必须排在同一位次（否则同一版本会有两个排序值）。
func TestSortKeyPadsMissingSegments(t *testing.T) {
	if SortKey([]int{2}) != SortKey([]int{2, 0, 0}) {
		t.Fatalf("2 与 2.0.0 应等值：%d vs %d", SortKey([]int{2}), SortKey([]int{2, 0, 0}))
	}
}

// 段宽必须容纳"每段 6 位十进制"这一解析上限，否则不同版本会撞同一个排序键。
// 旧编码（minor*1_000）下 1.1000 与 2.0 同为 2_000_000，排序并列且无法察觉。
func TestSortKeySegmentWidthPreventsCollision(t *testing.T) {
	if SortKey([]int{1, 1000}) == SortKey([]int{2, 0}) {
		t.Fatalf("1.1000 与 2.0 撞了同一个键：%d", SortKey([]int{1, 1000}))
	}
	if SortKey([]int{1, 1000}) >= SortKey([]int{2, 0}) {
		t.Fatalf("1.1000 应排在 2.0 之前：%d vs %d", SortKey([]int{1, 1000}), SortKey([]int{2, 0}))
	}
	// patch 位同理：1.0.1000 不能与 1.1.0 撞。
	if SortKey([]int{1, 0, 1000}) == SortKey([]int{1, 1, 0}) {
		t.Fatalf("1.0.1000 与 1.1.0 撞了同一个键：%d", SortKey([]int{1, 0, 1000}))
	}
}

// 每段最大 999999（解析拒绝 7 位以上）：最大键约 1e18，仍在 int64（9.2e18）内，
// 且严格有序——所以"段宽 1e6"不会以溢出换取不撞键。
func TestSortKeyNoOverflowAtMaxSegments(t *testing.T) {
	max := SortKey([]int{999999, 999999, 999999})
	prev := SortKey([]int{999998, 999999, 999999})
	if max <= 0 || prev <= 0 {
		t.Fatalf("最大段溢出成非正数：max=%d prev=%d", max, prev)
	}
	if max <= prev {
		t.Fatalf("最大段应严格大于次大段：max=%d prev=%d", max, prev)
	}
	// 1e18 量级的上界估计：超过说明编码用掉了不安全的位宽。
	if max > 9_000_000_000_000_000_000 {
		t.Fatalf("最大键 %d 已贴近 int64 上限", max)
	}
}

// 零值 Policy 必须等价于 DefaultPolicy()（调用方常忘记初始化）。
func TestPolicyZeroValueFallsBackToDefault(t *testing.T) {
	if got := Parse(Policy{}, "Miku_v2"); !got.HasVersion || got.VersionLabel != "v2" {
		t.Fatalf("零值 Policy 应回落到默认策略：%+v", got)
	}
}

// TestParseRejectsInvalidUTF8 钉住"非法 UTF-8 名字不参与版本分组"。
//
// 事故形状（SQLite 后端可复现）：两个**不同**的 GBK 文件名在 widthNormalize 里被逐 rune
// 折成 U+FFFD 序列，于是折成同一个组键，被误并成"同一模型的两个版本"——两个无关模型
// 在列表里变成一行，版本下拉把它们并列。扫描边界已经拒收这类名字，这里是纵深防御。
func TestParseRejectsInvalidUTF8(t *testing.T) {
	p := DefaultPolicy()
	// 两个只差一个字节的 GBK 名字（初音 / 初音）。
	a := string([]byte{0xb3, 0xf5, 0xd2, 0xf4}) + "_1.0"
	b := string([]byte{0xb3, 0xf5, 0xd2, 0xf5}) + "_1.0"

	pa, pb := Parse(p, a), Parse(p, b)
	if pa.HasVersion || pb.HasVersion {
		t.Fatalf("非法 UTF-8 名字不该被识别出版本：%+v / %+v", pa, pb)
	}
	if pa.GroupKey != "" || pb.GroupKey != "" {
		t.Fatalf("非法 UTF-8 名字不该产生组键（会让不同文件并成一组）：%q / %q", pa.GroupKey, pb.GroupKey)
	}
	if pa.GroupKey == pb.GroupKey && pa.GroupKey != "" {
		t.Fatalf("两个不同名字得到了同一个组键：%q", pa.GroupKey)
	}
}
