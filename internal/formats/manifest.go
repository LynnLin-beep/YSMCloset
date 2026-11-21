package formats

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// ManifestInfo 是清单里与「引擎要求」相关的版本声明（ADR 0003 §5、设计稿 §7）。
//
// 为什么单独读一次清单而不是从 FormatMatch 里拿：FormatMatch 是**探测结论**
// （家族/格式版本/置信度），它经 worker 协议往返（api/worker-protocol.md，已冻结），
// 加字段等于改协议；而引擎要求只是备注预填用的展示信息，不值得为它动协议。
// 两者共用同一份 manifestHeader 解析，字段口径不会漂移。
type ManifestInfo struct {
	// MinEngineVersion 是 `min_engine_version` 归一后的原文：字符串形态原样保留，
	// Bedrock 常见的数组形态 `[1,16,0]` 按 "." 连接成 "1.16.0"（元素是整数字符串如
	// `[1,"16",0]` 也接受）；无法解释的形态（对象/布尔/单数字/数组含非整数，如
	// `null`、小数、非数字字符串）为空串（见 parseEngineVersion）。
	MinEngineVersion string `json:"minEngineVersion,omitempty"`
	// FormatVersion 是清单 `format_version` 原文（清单格式版本）。
	FormatVersion string `json:"formatVersion,omitempty"`
}

// Requirement 返回用于预填备注的版本串：优先 min_engine_version，缺失时退回 format_version。
//
// 两个来源的语义不同（引擎最低要求 vs 清单格式版本），但设计稿 §7 明确允许这条退路：
// 真实导出包大多不写 min_engine_version，只写 format_version。
// 两者都没有时返回空串——调用方据此留空，**不得**编造（读不到 ≠ 猜一个）。
func (m ManifestInfo) Requirement() string {
	if m.MinEngineVersion != "" {
		return m.MinEngineVersion
	}
	return m.FormatVersion
}

// ReadManifestInfo 读取包根清单的引擎相关声明。
//
// 没有清单（老包的纯几何目录）返回零值与 nil：清单缺失表示"没有声明"，不是错误。
// 清单损坏或容器不可读（受保护 `.ysm`）返回错误，调用方留空并记日志。
//
// 容器层复用 OpenSnapshot：路径穿越/符号链接/包根唯一性等校验只允许有一份实现，
// 备注预填不该开一条绕过它们的旁路。
func ReadManifestInfo(ctx context.Context, snap SourceSnapshot, lim Limits) (ManifestInfo, error) {
	lim = lim.WithDefaults()
	c, err := OpenSnapshot(ctx, snap, lim)
	if err != nil {
		return ManifestInfo{}, err
	}
	defer func() { _ = c.Close() }()

	rel, ok := firstEntry(c.Entries(), isManifestFile)
	if !ok {
		return ManifestInfo{}, nil
	}
	// 用 MaxEntryBytes 而不是探测窗口：探测只需要头部证据，预填要的是完整文档，
	// 截断的 JSON 解析必然失败，大清单会因此永远拿不到引擎要求。
	raw, err := c.Read(ctx, rel, lim.MaxEntryBytes)
	if err != nil {
		return ManifestInfo{}, err
	}
	doc, err := parseManifest(raw)
	if err != nil {
		return ManifestInfo{}, err
	}
	return ManifestInfo{
		MinEngineVersion: parseEngineVersion(doc.MinEngineVersion),
		FormatVersion:    doc.FormatVersion,
	}, nil
}

// parseEngineVersion 宽容解析清单的 `min_engine_version`。
//
// 真实素材里两种写法都存在：
//   - 字符串 `"min_engine_version": "1.16.0"`；
//   - Bedrock 系导出工具常见的数组 `"min_engine_version": [1,16,0]`（按 "." 连接）。
//
// 其它形态（对象、布尔、单数字、数组里含非整数）返回空串——备注预填的规矩是
// "读不到就留空"，猜一个引擎要求比留空更有害（用户会照着错的版本去升降游戏）。
// 数组元素是**整数字符串**（`[1,"16",0]`）仍然接受：它同样是一个明确的整数声明。
//
// 这个函数**只做归一，不做校验**：它不判断版本号是否真实存在。
func parseEngineVersion(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var asString string
	if err := json.Unmarshal(trimmed, &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	// 为什么不用 []json.Number：JSON 的 null 解进非指针标量是**无操作**，
	// 于是 [1,null,0] 会静默变成空串元素并拼出 "1..0"；json.Number 又接受 1.16 这种小数，
	// [1.16,0] 会拼出 "1.16.0"。两者都是"猜出来的版本"，与"读不到就留空"相悖。
	// 改为逐元素判定：只有整数（含整数字符串）参与拼接，任一元素不合格则整条留空。
	var asArray []any
	if err := json.Unmarshal(trimmed, &asArray); err != nil {
		return ""
	}
	if len(asArray) == 0 {
		return ""
	}
	parts := make([]string, 0, len(asArray))
	for _, elem := range asArray {
		part, ok := engineVersionPart(elem)
		if !ok {
			return ""
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ".")
}

// engineVersionPart 把数组里的一个元素转成十进制整数串。
//
// 只接受整数与整数字符串：`min_engine_version` 的形状是 major.minor.patch，
// 出现 null/小数/非数字字符串/嵌套结构说明作者写的不是这个字段该有的值。
// 用 1<<53 作界是因为超出这个范围的 float64 已无法精确表示整数，
// 猜出来的十进制串可能已经不是作者写的那个数。
//
// 负数一律拒绝：原来 `[-1,0,0]` 会被归一成 "-1.0.0"，给用户一个不存在的引擎版本；
// 版本段是"第几段"，没有负数的语义，与小数/null 一样属于"猜不出来的版本"→ 留空。
// 判据用 `v < 0` 而不是 math.Signbit：JSON 允许写 -0（Signbit 为真），而 -0 归一成 "0"
// 与 0 完全同义，不该因为一个符号位被判成"猜不出来的版本"。
func engineVersionPart(elem any) (string, bool) {
	switch v := elem.(type) {
	case float64:
		if v != math.Trunc(v) || v < 0 || math.Abs(v) > 1<<53 {
			return "", false
		}
		return strconv.FormatInt(int64(v), 10), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 0 {
			return "", false
		}
		return strconv.FormatInt(n, 10), true
	default:
		// nil（null）、bool、[]any、map[string]any 都属于"不是整数"。
		return "", false
	}
}
