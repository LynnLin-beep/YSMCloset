package formats

import (
	"fmt"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// YSMHeader 是一次 `.ysm` 头部探测的完整结果。
//
// 为什么需要它：M0 冻结的 FormatMatch（types.go，由 lead 维护）只有
// family/version/versionBucket/confidence/evidence，装不下能力与结构化诊断；
// 受保护容器要表达的「只能索引 + PROTECTED_PACKAGE」因此放在这个结果里，
// 由调用方（未来的 ingest/审核面）转写到 revision 的能力与诊断字段。
//
// 注意：本类型不是官方 `.ysm` 规范的抽象，只是本工具探测约定的承载。
type YSMHeader struct {
	// Match 是探测结果；Family 恒为 FamilyYSM，VersionBucket 一定被填。
	Match FormatMatch
	// MagicOffset 是 "YSM" 在头部窗口里的偏移（正常文件为 0）。
	MagicOffset int
	// HasVersionByte 报告头部是否真的带有版本字节。
	HasVersionByte bool
	// VersionByte 是紧跟魔数的原始版本字节（HasVersionByte 为 false 时为 0）。
	VersionByte byte
	// Protected 报告是否命中受保护/加密标记位 YSMFlagProtected。
	Protected bool
	// Capabilities 是该容器在本工具里**允许报告**的能力：一律仅索引。
	// 受保护容器与普通 `.ysm` 在本里程碑都是这个上限（解码尚未实现，
	// 受保护容器另有硬性理由：不解密）。
	Capabilities domain.CapabilitySet
	// Diagnostics 是结构化诊断；受保护容器固定给出 CodeProtectedPackage。
	Diagnostics []domain.Diagnostic
}

// ProbeYSMHeader 解析头部字节并给出家族、版本、分桶、受保护判定、能力与诊断。
//
// 第二个返回值 ok 为 false 表示「头部不是 `.ysm` 容器」，此时 YSMHeader 为零值。
// 版本字节无法确认时 Version 为空且 VersionBucket 为 VersionBucketUnknown：
// 未知版本不是损坏（设计稿 §5.1 第 3 条），调用方不得据此报损坏错误。
func ProbeYSMHeader(head []byte) (YSMHeader, bool) {
	off, ok := ysmMagicOffset(head)
	if !ok {
		return YSMHeader{}, false
	}

	h := YSMHeader{
		MagicOffset:  off,
		Match:        FormatMatch{Family: FamilyYSM, Confidence: 0.7},
		Capabilities: YSMIndexOnlyCapabilities(),
	}
	h.Match.Evidence = []Evidence{{Code: EvidenceYSMMagic}}

	// 版本字节紧跟魔数。缺失（只有魔数、文件被截断）按未知处理。
	if pos := off + len(YSMMagic); pos < len(head) {
		h.HasVersionByte = true
		h.VersionByte = head[pos]
	}
	if v := ysmKnownVersionByte(h.VersionByte); h.HasVersionByte && v != "" {
		h.Match.Version = v
	} else {
		h.Match.Evidence = append(h.Match.Evidence, Evidence{
			Code:   EvidenceYSMVersionUnknown,
			Detail: ysmVersionByteDetail(h.HasVersionByte, h.VersionByte),
		})
	}
	h.Match.VersionBucket = versionBucket(h.Match.Version)

	// 受保护标记：版本字节之后的头部窗口内出现 YSMFlagProtected。
	if ysmHasProtectedFlag(head, off) {
		h.Protected = true
		h.Match.Evidence = append(h.Match.Evidence, Evidence{Code: EvidenceYSMProtected})
		h.Diagnostics = append(h.Diagnostics, domain.Diagnostic{
			Code:    CodeProtectedPackage,
			Message: "protected ysm container: index-only; decryption is not attempted",
		})
	}
	return h, true
}

// YSMIndexOnlyCapabilities 返回 `.ysm` 家族在本里程碑的能力上限：
// 索引可用，静态与轮盘不可用（解码属 M3 之后；受保护容器永不解密）。
func YSMIndexOnlyCapabilities() domain.CapabilitySet {
	return domain.CapabilitySet{
		Indexed: domain.CapabilityOK,
		Static:  domain.CapabilityUnavailable,
		Wheel:   domain.CapabilityUnavailable,
	}
}

// ysmMagicOffset 在前 YSMHeaderLen 字节内查找 ASCII 魔数 "YSM"，返回偏移。
//
// 判定口径（本工具的约定，不代表官方格式）：
//  1. 魔数必须整体落在头部 16 字节窗口内（偏移 0..13）。
//  2. 魔数之后若还有字节，该字节必须像「版本字节之后的控制区」：
//     0x00（现有的 `YSM<ver>\x00` 终止符）或任意 < 0x20 的标记字节。
//     这条是为了不把普通文本（如 "YSMATH..."）当容器，属于保守误判防护。
func ysmMagicOffset(b []byte) (int, bool) {
	window := len(b)
	if window > YSMHeaderLen {
		window = YSMHeaderLen
	}
	for off := 0; off+len(YSMMagic) <= window; off++ {
		if string(b[off:off+len(YSMMagic)]) != YSMMagic {
			continue
		}
		// 紧跟版本字节的那一个字节（存在时）必须是终止符或标记区字节。
		if after := off + len(YSMMagic) + 1; after < len(b) && !ysmHeaderTailByteOK(b[after]) {
			continue
		}
		return off, true
	}
	return -1, false
}

// ysmHeaderTailByteOK 报告「版本字节之后」的字节是否像头部/标记区字节。
func ysmHeaderTailByteOK(c byte) bool { return c == 0x00 || c < 0x20 }

// ysmHasProtectedFlag 在「版本字节之后」的头部窗口里查找受保护标记位。
//
// 搜索区间是 [magicOff+len(YSMMagic)+1, magicOff+YSMHeaderLen)，即第 4 字节（版本）
// 之后、最多第 16 字节之前。区间内的字节搜索是保守口径：宁可把恰好含 0x01 的头部
// 标成受保护（只索引、不解密），也不冒险去解密一个可能受保护的包。
func ysmHasProtectedFlag(head []byte, magicOff int) bool {
	start := magicOff + len(YSMMagic) + 1
	end := magicOff + YSMHeaderLen
	if end > len(head) {
		end = len(head)
	}
	for i := start; i < end; i++ {
		if head[i] == YSMFlagProtected {
			return true
		}
	}
	return false
}

// ysmKnownVersionByte 把版本字节映射为已登记的版本字符串；其它一律返回空（未知）。
func ysmKnownVersionByte(b byte) string {
	switch b {
	case '1', '2', '3':
		return string(b)
	}
	return ""
}

// ysmVersionByteDetail 给出不含路径的版本字节说明，便于诊断取证。
func ysmVersionByteDetail(has bool, b byte) string {
	if !has {
		return "absent"
	}
	return fmt.Sprintf("0x%02x", b)
}
