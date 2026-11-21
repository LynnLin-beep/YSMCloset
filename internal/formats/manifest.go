package formats

import "context"

// ManifestInfo 是清单里与「引擎要求」相关的版本声明（ADR 0003 §5、设计稿 §7）。
//
// 为什么单独读一次清单而不是从 FormatMatch 里拿：FormatMatch 是**探测结论**
// （家族/格式版本/置信度），它经 worker 协议往返（api/worker-protocol.md，已冻结），
// 加字段等于改协议；而引擎要求只是备注预填用的展示信息，不值得为它动协议。
// 两者共用同一份 manifestHeader 解析，字段口径不会漂移。
type ManifestInfo struct {
	// MinEngineVersion 是清单 `min_engine_version` 原文（作者声明的最低引擎版本）。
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
	return ManifestInfo{MinEngineVersion: doc.MinEngineVersion, FormatVersion: doc.FormatVersion}, nil
}
