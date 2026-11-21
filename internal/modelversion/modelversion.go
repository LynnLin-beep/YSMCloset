// Package modelversion 识别"同一模型的不同版本"，例如 初音_未来_1.0.ysm 与 初音_未来_2.0.ysm。
//
// 只认显式版本词元（v1.2 / 1.0 / 1.2.3）；纯整数（002、3）不算版本——
// 真实素材里它们多是编号，识别会把不相干的模型并成一组（ADR 0003 §1）。
//
// 本包全是纯函数：不碰数据库、不碰文件系统。ingest 与两个存储适配器都调用同一份判定，
// 否则"同一个文件在不同入口算出不同的组键"，分组会随入库路径而漂移。
package modelversion

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ysm-model-manager/ymm/internal/textnorm"
)

// Policy 是识别策略。零值请用 DefaultPolicy()。
type Policy struct{ MaxLabelLen int }

// DefaultPolicy 返回默认策略。
func DefaultPolicy() Policy { return Policy{MaxLabelLen: 16} }

// Parsed 是识别结果。
type Parsed struct {
	Title        string // 剥掉版本词元后的原文标题（保留原写法，用于展示）
	GroupKey     string // 归一后的组键（用于判断"同一个模型"），非空
	VersionLabel string // 版本词元原文，如 "v2"、"1.10"
	VersionSort  int64  // 数值排序键，无版本时为 0
	HasVersion   bool
}

// Parse 解析文件名（可带扩展名）或目录名。
//
// base 必须是**单个路径段**：传 "dir/模型_1.0.ysm" 不会报错，但 "/" 不是分隔符，
// 整串会被当成名称，Title 因此带上目录名、组键随之算错。取末段是调用方的事
// （ingest 从来源相对路径取最后一段）。
func Parse(p Policy, base string) Parsed {
	if p.MaxLabelLen <= 0 {
		p = DefaultPolicy()
	}
	name := stripExt(base)
	sep, idx := trailingSeparator(name)
	if idx < 0 {
		return plain(name)
	}
	token := name[idx+1:]
	label, parts, ok := parseVersionToken(p, token)
	if !ok {
		return plain(name)
	}
	title := strings.TrimRight(name[:idx], string(sep))
	key := NormalizeTitle(title)
	// 整名就是版本（"1.0.ysm"）或标题被剥空（"_1.0"、" 2.10"）时不分组：
	// 空标题只会归一成空组键，把所有这类文件并进同一个组，风险大于收益
	// （ledger 冲突①：极少数只以版本号命名的包需人工规整）。
	if key == "" {
		return plain(name)
	}
	return Parsed{
		Title:        title,
		GroupKey:     key,
		VersionLabel: label,
		VersionSort:  SortKey(parts),
		HasVersion:   true,
	}
}

// plain 返回"没有版本"的结果：整名当标题。组键仍要归一，
// 这样 初音 未来.ysm 与 初音_未来.ysm 这类无版本文件也能收敛到一起。
func plain(name string) Parsed {
	return Parsed{Title: name, GroupKey: groupKey(name)}
}

// groupKey 归一标题，并保证结果非空。
//
// 归一会吃掉分隔符："_ _" 归一后是空串。若把空串当组键，
// 所有"只有分隔符"的名字会被并成一组（且组标题为空），所以退回原文——
// 原文不同的名字至少不会互相误并。
func groupKey(s string) string {
	if key := NormalizeTitle(s); key != "" {
		return key
	}
	return s
}

// SortKey 把版本段映射成可比较的数值键（1.10 > 1.9；字符串比较会排错）。
//
// 编码：major*1e12 + minor*1e6 + patch。
//
// 段宽取 1e6 而不是 1e3，是因为解析允许每段 6 位十进制（parseVersionToken 拒绝 7 位以上），
// 段宽必须 ≥ 该上限，否则 1.1000 与 2.0 会撞同一个键——排序并列且没有任何报错，
// 属于"看起来正常但顺序是错的"这类最难发现的缺陷。
// 上限：999999*1e12 + 999999*1e6 + 999999 ≈ 1.0e18，在 int64（9.2e18）内，不会溢出。
func SortKey(parts []int) int64 {
	// 段宽与段数一一对应：下标 i 的权重是 1e(6*(2-i))。
	weights := [...]int64{1_000_000_000_000, 1_000_000, 1}
	var key int64
	for i, w := range weights {
		v := 0
		if i < len(parts) {
			v = parts[i]
		}
		key += int64(v) * w
	}
	return key
}

// NormalizeTitle 归一标题（NFKC/大小写/全半角/空白折叠），连续分隔符折叠为单个 "_"。
//
// 走 internal/textnorm 而不是自己实现：组键与检索键必须用同一套归一，
// 否则"检索能命中但分组命中不了"。
func NormalizeTitle(s string) string {
	return collapseSeparators(textnorm.Normalize(strings.TrimSpace(s)))
}

// isSeparator 是版本词元分隔符的唯一判定来源。
//
// 识别（trailingSeparator）与归一（collapseSeparators）必须共用它：
// 若一边认 tab 一边不认，"模型\t1.0" 会被归一成 "模型_1.0" 却不算版本，
// 同一个名字在两处得到互相矛盾的结论。
func isSeparator(r rune) bool {
	return r == '_' || r == '-' || r == ' ' || r == '\t'
}

func collapseSeparators(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSep := false
	for _, r := range s {
		if isSeparator(r) {
			if !prevSep {
				b.WriteRune('_')
			}
			prevSep = true
			continue
		}
		prevSep = false
		b.WriteRune(r)
	}
	return strings.Trim(b.String(), "_")
}

// knownExts 是允许剥离的扩展名清单（小写，匹配时忽略大小写）。
//
// 不能用"最后一个点"的启发式：版本号本身含点，Miku_VER3.1.4 会被截成 VER3.1，
// 版本词元就认不出来了（ledger 冲突②）。清单外扩展留在名称里，
// 于是 "模型_1.0.tar" 不算版本——可预期、可扩展的代价。
var knownExts = []string{
	".ysm", ".zip", ".7z", ".png", ".jpg", ".jpeg", ".gif", ".webp",
	".json", ".txt", ".md", ".glb", ".gltf", ".bbmodel",
}

// stripExt 剥掉允许清单里的扩展名，取最长匹配。
//
// 最长匹配 + 不依赖清单顺序：若将来加入互为后缀的扩展名（".z" / ".7z"），
// 结果也与遍历顺序无关，不会变成"每次跑出不同组键"的不确定行为。
func stripExt(base string) string {
	best := ""
	for _, ext := range knownExts {
		if len(base) <= len(ext) || len(ext) <= len(best) {
			continue // 不留空名；等长后缀只可能完全相同
		}
		if strings.EqualFold(base[len(base)-len(ext):], ext) {
			best = ext
		}
	}
	if best == "" {
		return base
	}
	return base[:len(base)-len(best)]
}

// trailingSeparator 返回最后一个分隔符及其字节位置；没有则返回 -1。
// 只看末尾一段：版本词元必须在名称结尾（"模型_1.0_beta" 不是版本）。
func trailingSeparator(name string) (rune, int) {
	for i := len(name); i > 0; {
		r, size := utf8.DecodeLastRuneInString(name[:i])
		if isSeparator(r) {
			return r, i - size
		}
		i -= size
	}
	return 0, -1
}

// parseVersionToken 判断末段是否为显式版本词元。
func parseVersionToken(p Policy, token string) (string, []int, bool) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || len(trimmed) > p.MaxLabelLen {
		return "", nil, false
	}
	lower := strings.ToLower(trimmed)
	rest := trimmed
	switch {
	case strings.HasPrefix(lower, "version"):
		rest = trimmed[len("version"):]
	case strings.HasPrefix(lower, "ver"):
		rest = trimmed[len("ver"):]
	case strings.HasPrefix(lower, "v"):
		rest = trimmed[1:]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", nil, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) > 3 {
		return "", nil, false
	}
	explicit := rest != trimmed // 有 v/ver/version 前缀
	nums := make([]int, 0, len(parts))
	for _, part := range parts {
		if part == "" || len(part) > 6 {
			return "", nil, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return "", nil, false
		}
		nums = append(nums, n)
	}
	// 纯整数（无点、无前缀）不算版本：002、3 这类编号在素材里大量存在，
	// 当成版本会把不相干的模型并成一组（ADR 0003 §1）。
	if !explicit && len(nums) == 1 {
		return "", nil, false
	}
	return trimmed, nums, true
}
