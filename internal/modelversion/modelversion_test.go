package modelversion

import "testing"

func TestParseRecognizesExplicitVersions(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		base    string
		title   string
		label   string
		sortKey int64
		has     bool
	}{
		{"初音_未来_1.0.ysm", "初音_未来", "1.0", 1_000_000_000_000, true},
		{"初音_未来_1.10.ysm", "初音_未来", "1.10", 1_000_010_000_000, true},
		{"初音_未来_1.9.zip", "初音_未来", "1.9", 1_000_009_000_000, true},
		{"Miku_v2", "Miku", "v2", 2_000_000_000_000, true},
		{"Miku_VER3.1.4", "Miku", "VER3.1.4", 3_000_001_000_004, true},
		{"模型 2.10", "模型", "2.10", 2_000_010_000_000, true},
		{"初音_未来 002", "初音_未来 002", "", 0, false},
		{"初音未来", "初音未来", "", 0, false},
		{"1.0.ysm", "1.0", "", 0, false}, // 整名即版本 → 不分组（见 ledger 冲突①）
	}
	// sortKey 期望值 = major*1e12 + minor*1e6 + patch（段宽 1e6，见 SortKey 注释）。
	for _, c := range cases {
		got := Parse(p, c.base)
		if got.Title != c.title || got.VersionLabel != c.label || got.VersionSort != c.sortKey || got.HasVersion != c.has {
			t.Fatalf("Parse(%q) = %+v, want title=%q label=%q sort=%d has=%v", c.base, got, c.title, c.label, c.sortKey, c.has)
		}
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
	for _, base := range []string{"_1.0.ysm", "-v2", " 2.10"} {
		got := Parse(p, base)
		if got.HasVersion {
			t.Fatalf("Parse(%q) 不应识别为版本：%+v", base, got)
		}
		if got.Title == "" || got.GroupKey == "" {
			t.Fatalf("Parse(%q) 产生空标题或空组键：%+v", base, got)
		}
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

// 段数不足按 0 补齐：1 与 1.0 必须排在同一位次（否则同一版本会有两个排序值）。
func TestSortKeyPadsMissingSegments(t *testing.T) {
	if SortKey([]int{2}) != SortKey([]int{2, 0, 0}) {
		t.Fatalf("1 与 1.0 应等值：%d vs %d", SortKey([]int{2}), SortKey([]int{2, 0, 0}))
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
