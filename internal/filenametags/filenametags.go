// Package filenametags 实现"文件名 ↔ 自定义标签"的纯逻辑部分：解析文件名词元、
// 按标签集合生成目标文件名、计算缺失标签。
//
// 本包是纯函数库，供上层（scanner / app / httpapi）使用：
//   - 不读写文件、不碰数据库、不做网络 I/O；
//   - 不做改名决策（是否允许改名、目标是否冲突、根是否开启，都由上层判断）；
//   - 只有内存中的字符串处理与 textnorm 归一。
//
// # 文件名语义（上层与测试都依赖这些选择）
//
//   - 分隔符固定为 Policy.Separator（默认 "_"）。词元 = 分隔符切分后的非空片段。
//   - 扩展名：与 filepath.Ext 相同的切分点——取**最后一个点**及其后的全部字符，
//     含点、大小写原样保留；点前面即使还有别的点也不管，那些点保留在词元里
//     （`aa.bb.cc.ysm` 的词元是 `aa.bb.cc`，扩展名是 `.ysm`）。
//     例外：点后没有字符（`aa.`）时不算扩展名，点留在词元内。
//   - 以点开头的隐藏文件（`.ysm`、`.aa_bb`）按上面的规则**没有词元**，只有扩展名。
//     Parse 不因此报错（空名字也返回零词元），上层不要把"零词元"当成可改名的依据。
//   - 无扩展名（目录、或名字里没有点）：整串都是词元，Ext 为空串。
//   - 空词元（连续分隔符、首尾分隔符、纯空白片段）直接丢弃；词元两端空白被 trim，
//     词元内部空白保留。
//   - 词元含路径分隔符（'/' 或 '\\'）、控制字符，或长度超过 Policy.MaxTokenLen
//     （按 Unicode 字符计，不按字节）→ 返回 ErrInvalidName。跨平台行为一致：
//     两个斜杠一律视为非法，不看当前操作系统。
//
// # 大小写与全半角
//
// 标签规范名与文件名词元的比较一律走 textnorm.Normalize（NFKC → casefold →
// 空白折叠），再把归一结果里的空格替换成 '-'：这样 `AA` 与 `aa`、`ＡＡ`、
// `初音 未来` 与 `初音-未来` 都被视为同一个词元。词元自身保留原大小写/宽度，
// 只有**新追加**的词元使用规范形式。
package filenametags

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// 默认值集中在 DefaultPolicy；零值 Policy 也能被安全归一（见 Policy.normalized），
// 但那只是防御，正常调用方应当使用 DefaultPolicy()。
const (
	defaultSeparator   = "_"
	defaultMaxTokenLen = 64
	defaultMaxTokens   = 16
)

var (
	// ErrInvalidName 表示文件名/词元不合法（空词元、含路径分隔符或控制字符、超长）。
	ErrInvalidName = errors.New("filenametags: invalid name")
	// ErrTooManyTokens 表示结果词元数超过 Policy.MaxTokens。
	ErrTooManyTokens = errors.New("filenametags: too many tokens")
)

// Policy 是同步策略。零值不可用，用 DefaultPolicy()。
type Policy struct {
	// Separator 是文件名分隔符，默认 "_"。空串会被当作默认值。
	Separator string
	// EnabledTypes 是参与同步的标签类型，默认 []domain.TagType{domain.TagCustom}。
	// nil → 用默认值；显式的空切片 []domain.TagType{} → 一个类型都不参与（关闭同步）。
	EnabledTypes []domain.TagType
	// MaxTokenLen 是单个词元的字符数上限（按 Unicode 字符计），默认 64。
	MaxTokenLen int
	// MaxTokens 是文件名词元总数上限，默认 16。
	MaxTokens int
}

// DefaultPolicy 返回默认策略：`_` 分隔、仅 custom 参与、词元 ≤64 字符、总数 ≤16。
//
// 每次调用返回独立的 EnabledTypes 切片，调用方改写它不会影响后续调用。
func DefaultPolicy() Policy {
	return Policy{
		Separator:    defaultSeparator,
		EnabledTypes: []domain.TagType{domain.TagCustom},
		MaxTokenLen:  defaultMaxTokenLen,
		MaxTokens:    defaultMaxTokens,
	}
}

// normalized 只补齐"字面量为空会导致 panic 或荒谬行为"的字段：
// 没有分隔符就无法切分，上限 ≤0 会让任何名字都非法。这不是鼓励使用零值。
func (p Policy) normalized() Policy {
	if p.Separator == "" {
		p.Separator = defaultSeparator
	}
	if p.MaxTokenLen <= 0 {
		p.MaxTokenLen = defaultMaxTokenLen
	}
	if p.MaxTokens <= 0 {
		p.MaxTokens = defaultMaxTokens
	}
	if p.EnabledTypes == nil {
		p.EnabledTypes = []domain.TagType{domain.TagCustom}
	}
	return p
}

// Name 是解析结果。
type Name struct {
	// Stems 是词元，保持原顺序（原样大小写，已 trim）。没有词元时是空切片而非 nil。
	Stems []string
	// Ext 含点，如 ".ysm"；目录或无扩展名时为空串。
	Ext string
}

// Parse 解析文件名（不含目录部分）。
//
// 规则见包文档：扩展名取最后一个点之后（点后无字符则不算扩展名），其余部分按
// Separator 切分，丢弃空词元，词元 trim 两端空白；词元为空、含路径分隔符或控制
// 字符、或超过 MaxTokenLen → ErrInvalidName（错误里包了具体原因，可用 errors.Is 判断）。
//
// `aa/bb.ysm` 这类含目录部分/路径分隔符的输入属于调用方错误，返回 ErrInvalidName，
// 而不是悄悄取其 basename——本包不做路径语义，只认单个文件名。
func Parse(p Policy, base string) (Name, error) {
	p = p.normalized()

	// 非法 UTF-8 直接拒绝：词元会被写进文件名与标签表（utf8mb4），
	// 而且 tokenCanon 的逐 rune 归一会把非法字节折成 U+FFFD——不同的名字因此可能折成
	// 同一个词元，互相覆盖。扫描边界已经拒收这类名字（internal/scanner 的 validName），
	// 这里是不依赖调用方的纵深防御。
	if !utf8.ValidString(base) {
		return Name{}, fmt.Errorf("%w: %q 不是合法 UTF-8", ErrInvalidName, base)
	}
	// 整个名字先过字符检查：这样"被丢弃的空片段里藏控制字符"也能被发现。
	if i := strings.IndexAny(base, `/\`); i >= 0 {
		return Name{}, fmt.Errorf("%w: %q 含路径分隔符 %q", ErrInvalidName, base, base[i:i+1])
	}
	if err := checkChars(base); err != nil {
		return Name{}, fmt.Errorf("%w: %q 含控制字符", ErrInvalidName, base)
	}

	stemPart, ext := splitExt(base)

	stems := make([]string, 0, 4)
	for _, raw := range strings.Split(stemPart, p.Separator) {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue // 空词元：连续/首尾分隔符、纯空白片段
		}
		if err := validateToken(p, tok); err != nil {
			return Name{}, err
		}
		stems = append(stems, tok)
	}
	return Name{Stems: stems, Ext: ext}, nil
}

// splitExt 把 base 切成"词元部分"和"扩展名"。
//
// 与 filepath.Ext 的切分点一致：最后一个点及其之后就是扩展名，含点、保留原大小写。
// 唯一的差别是点后没有字符（"."、"aa."）时扩展名为空——那不是真实扩展名。
func splitExt(base string) (stem, ext string) {
	i := strings.LastIndexByte(base, '.')
	if i < 0 || i == len(base)-1 {
		return base, ""
	}
	return base[:i], base[i:]
}

// validateToken 校验单个词元：非空、字符数 ≤ MaxTokenLen、无路径分隔符/控制字符。
func validateToken(p Policy, tok string) error {
	if tok == "" {
		return fmt.Errorf("%w: 空词元", ErrInvalidName)
	}
	if n := utf8.RuneCountInString(tok); n > p.MaxTokenLen {
		return fmt.Errorf("%w: 词元 %q 有 %d 个字符，超过上限 %d", ErrInvalidName, tok, n, p.MaxTokenLen)
	}
	if err := checkChars(tok); err != nil {
		return fmt.Errorf("%w: 词元 %q 含路径分隔符或控制字符", ErrInvalidName, tok)
	}
	return nil
}

// checkChars 报告 s 是否只含安全字符：没有 '/'、'\\'，没有控制字符。
func checkChars(s string) error {
	if strings.ContainsAny(s, `/\`) {
		return errors.New("path separator")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return errors.New("control character")
		}
	}
	return nil
}

// tokenCanon 是词元的规范形式：textnorm.Normalize（NFKC → casefold → 空白折叠）
// 之后把空格与**分隔符**都换成 '-'，与 TokenFromTagName 的结果一致，
// 保证"比较"只有一种口径。
//
// 为什么连 `_` 也要换掉：`_` 是本包的分隔符（Policy.Separator）。一个叫 `black_rock`
// 的标签如果原样写进文件名，下次 Parse 会把它切成 `black` + `rock` 两个词元，
// 于是同步会**再建出两个标签**、名字变成 `black_black_rock_rock`——一个自我复制的
// 污染循环（没有报告项，reason 仍是 TAGGED/RENAMED）。换成 '-' 后它是**单个**词元，
// `Parse(Build(x))` 稳定。
//
// 例：`AA` → `aa`；`ＭＩＫＵ` → `miku`；`初音 未来` → `初音-未来`；
// `black_rock` → `black-rock`。
func tokenCanon(separator, s string) string {
	n := textnorm.Normalize(s)
	if n == "" {
		return ""
	}
	n = strings.ReplaceAll(n, " ", "-")
	if separator != "" && separator != "-" {
		n = strings.ReplaceAll(n, separator, "-")
	}
	return n
}

// Build 由词元与追加标签生成文件名。
//
// 语义（ADR 0002 §3）：
//   - Stems 保持原顺序原样输出，只在末尾追加；
//   - add 中按规范名（见 tokenCanon）**不在** Stems 里的项，去重后按规范名升序追加，
//     并且以**规范形式**写进文件名（`CC` → `cc`），这样重复运行结果稳定；
//   - 结果词元数 > MaxTokens → ErrTooManyTokens；
//   - 不合规的 add 项（归一后为空、含路径分隔符/控制字符、超过 MaxTokenLen）
//     **不参与同步**：跳过而不报错（ADR §3「不合规的词元不参与同步并进报告」）；
//     上层若要报告，用 TokenFromTagName 逐条校验来区分原因。
//   - Stems 自身不合规（空/含路径分隔符/控制字符/超长）→ ErrInvalidName：那是调用方
//     的错误输入，照单输出会写出非法文件名。Stems 两端空白会被 trim（与 Parse 一致）。
//
// 返回值 changed 表示"与输入文件名不同"。注意 Build 拿不到原始文件名的字面拼写，
// 只能把它按 Stems+Ext 重新渲染后比较，因此：
//   - 词元集合/顺序变化 → changed=true；
//   - 纯装饰性差异（`aa__bb_.ysm` 这种多余分隔符、词元两端空白）不会被报成变化。
//     上层若想连这种"字面归一"也一起修，请把 out 与真实 base 字符串再比一次。
//
// Build 是**只增不减**的：它从不删除词元。删除由上层策略决定。
func Build(p Policy, name Name, add []string) (out string, changed bool, err error) {
	p = p.normalized()

	tokens := make([]string, 0, len(name.Stems)+len(add))
	have := make(map[string]struct{}, len(name.Stems)+len(add))
	for _, raw := range name.Stems {
		tok := strings.TrimSpace(raw)
		if err := validateToken(p, tok); err != nil {
			return "", false, err
		}
		tokens = append(tokens, tok)
		have[tokenCanon(p.Separator, tok)] = struct{}{}
	}
	// 输入文件名按同一规则重新渲染：这是 changed 的比较基准。
	original := strings.Join(tokens, p.Separator) + name.Ext

	added := make([]string, 0, len(add))
	for _, raw := range add {
		tok := tokenCanon(p.Separator, raw)
		if _, ok := have[tok]; ok {
			continue // 空/重复（含大小写、全半角等价）都不追加
		}
		if validateToken(p, tok) != nil {
			continue // 不合规：不参与同步
		}
		have[tok] = struct{}{}
		added = append(added, tok)
	}
	sort.Strings(added)
	tokens = append(tokens, added...)

	if len(tokens) > p.MaxTokens {
		return "", false, fmt.Errorf("%w: 结果有 %d 个词元，超过上限 %d（%q）",
			ErrTooManyTokens, len(tokens), p.MaxTokens, original)
	}

	out = strings.Join(tokens, p.Separator) + name.Ext
	return out, out != original, nil
}

// TokenFromTagName 归一标签名为文件名词元：NFKC + casefold + 空白折叠（textnorm），
// 并把空白替换成 '-'，使"标签名"与"文件名词元"是同一套字符约定（下划线是分隔符，
// 所以标签名里的空格不能直接留在词元里）。
//
// 例：`初音 未来` → `初音-未来`；`ＭＩＫＵ` → `miku`；`a-b` → `a-b`（幂等）。
//
// 归一后为空（空串/纯空白）、含路径分隔符或控制字符、或超过 MaxTokenLen
// → ErrInvalidName。
func TokenFromTagName(p Policy, tagName string) (string, error) {
	p = p.normalized()
	// 非法 UTF-8 必须先拒绝：归一化会把非法字节折成 U+FFFD，于是 validateToken 看到的
	// 已经是"合法"文本，两个不同的坏名字会折成同一个词元、互相覆盖。
	if !utf8.ValidString(tagName) {
		return "", fmt.Errorf("%w: 标签名不是合法 UTF-8", ErrInvalidName)
	}
	tok := tokenCanon(p.Separator, tagName)
	if err := validateToken(p, tok); err != nil {
		return "", err
	}
	return tok, nil
}

// TokenEqual 报告两个词元是否等价：归一后比较，大小写/全半角/内部空白不敏感。
// 任一侧归一后为空 → false（空词元之间不算"等价"，避免把空标签当成命中）。
func TokenEqual(p Policy, a, b string) bool {
	ca, cb := tokenCanon(p.Separator, a), tokenCanon(p.Separator, b)
	if ca == "" || cb == "" {
		return false
	}
	return ca == cb
}

// DesiredTokens 返回"按当前标签应有的词元集合"：只含 EnabledTypes 类型（默认 custom），
// 归一后去重，按规范名升序。
//
// 归一后为空或超长的标签无法写进文件名（ADR §3「不合规的词元不参与同步」），
// 这里**静默跳过**；需要报告具体原因时，上层对每个标签调用 TokenFromTagName 取错误。
//
// 返回空切片而非 nil，便于调用方直接比较长度。
func DesiredTokens(p Policy, tags []domain.Tag) []string {
	p = p.normalized()
	enabled := make(map[domain.TagType]struct{}, len(p.EnabledTypes))
	for _, t := range p.EnabledTypes {
		enabled[t] = struct{}{}
	}
	out := make([]string, 0, len(tags))
	seen := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		if _, ok := enabled[tag.Type]; !ok {
			continue
		}
		// Name 是原文，Canonical 是归一后的唯一键；原文为空时退回 Canonical。
		src := tag.Name
		if strings.TrimSpace(src) == "" {
			src = tag.Canonical
		}
		tok, err := TokenFromTagName(p, src)
		if err != nil {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	sort.Strings(out)
	return out
}

// MissingTags 返回 tags 中文件名未包含的词元（用于扫描时提示/补标签）。
//
// 定义为 DesiredTokens（已按类型过滤、归一、去重、升序）减去文件名词元的规范集合，
// 所以顺序稳定、且与 Build 完全同一套比较口径。非法（空/超长）标签同样被跳过。
func MissingTags(p Policy, name Name, tags []domain.Tag) []string {
	have := make(map[string]struct{}, len(name.Stems))
	for _, stem := range name.Stems {
		if c := tokenCanon(p.Separator, stem); c != "" {
			have[c] = struct{}{}
		}
	}
	desired := DesiredTokens(p, tags)
	missing := make([]string, 0, len(desired))
	for _, tok := range desired {
		if _, ok := have[tok]; ok {
			continue
		}
		missing = append(missing, tok)
	}
	return missing
}
