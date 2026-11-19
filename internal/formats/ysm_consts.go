package formats

// 本文件集中 `.ysm` 版本矩阵相关的常量（M3）。
//
// 冻结边界：types.go 的 Family / FormatMatch / VersionBucketUnknown 由 lead 维护，
// 这里只**追加**新常量，不复制已有名字，也不改既有语义。
//
// 口径提醒（见 docs/compat/format-matrix.md）：
//   - 下面的魔数、版本字节与标记位是**本工具的探测约定**，用于索引与降级判定；
//     它不代表官方 `.ysm` 规范，也不构成「已支持该格式」的声明。
//   - 我们手上没有真实 `.ysm` 资产：所有样本都是代码里构造的合成字节流。

// `.ysm` 头部探测窗口与标记位。
const (
	// YSMHeaderLen 是参与魔数/版本/标记位判定的头部窗口长度（字节）。
	// 超出这个窗口的字节不参与家族与受保护判定。
	YSMHeaderLen = 16

	// YSMMagic 是 `.ysm` 容器的 ASCII 魔数。
	YSMMagic = "YSM"

	// YSMFlagProtected 是「受保护/加密容器」标记位（概念名 YSM_FLAG_PROTECTED）。
	//
	// 命中时本工具只登记索引：不尝试解密、不猜内容、不导出、不恢复密钥。
	YSMFlagProtected byte = 0x01
)

// 版本桶（设计稿 §5.2 的分桶口径；VersionBucketUnknown 在 types.go）。
const (
	VersionBucketLT4    = "<4"
	VersionBucket4To15  = "4-15"
	VersionBucket16To25 = "16-25"
	VersionBucket26To31 = "26-31"
	VersionBucketGE32   = ">=32"
)

// CodeProtectedPackage 是受保护容器的稳定诊断码。
//
// 语义：容器可识别、可索引，但静态/轮盘能力一律 unavailable；
// 本工具不做保护绕过、密钥处理或解包恢复（设计稿 §5.2 末段）。
const CodeProtectedPackage = "PROTECTED_PACKAGE"

// 探测证据码（写进 FormatMatch.Evidence，只含公开元数据）。
const (
	// EvidenceYSMMagic 命中 `.ysm` 魔数。
	EvidenceYSMMagic = "ysm_magic"
	// EvidenceYSMProtected 命中受保护标记位。
	EvidenceYSMProtected = "protected_package"
	// EvidenceYSMVersionUnknown 版本字节无法确认（未知 ≠ 损坏）。
	EvidenceYSMVersionUnknown = "ysm_version_unknown"
)
