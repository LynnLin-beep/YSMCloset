// Package formats 是格式探测与解码适配器。
//
// 边界（设计稿 §5.1 第 3 条、§5.3、§7.1）：
//   - Probe 只看实际签名与结构，扩展名只是线索；可表达"未知"，不把未知新版本当损坏。
//   - Decode 通过受限 worker 子进程完成，主进程按实际字节复核 worker 的声明。
//   - 所有输入按不可信数据处理：拒绝穿越/绝对路径/盘符/UNC/符号链接/规范化冲突，
//     限制项数与解压量，不递归解开嵌套归档。
package formats

import (
	"context"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// Family 是容器家族，取值与 api/worker-protocol.md 一致。
type Family string

const (
	FamilyPlainDir Family = "plain_dir"
	FamilyPlainZip Family = "plain_zip"
	FamilyYSM      Family = "ysm"
	FamilyUnknown  Family = "unknown"
)

// VersionBucket 把 .ysm V3 的版本分桶（设计稿 §5.2）；未知版本单独一桶。
const (
	VersionBucketUnknown = "version_unknown"
)

// Evidence 是一条探测证据。Detail 只含公开元数据，不含本机路径。
type Evidence struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// FormatMatch 是探测结果。Version 为空表示"版本未知"，与"损坏"是两件事。
type FormatMatch struct {
	Family        Family     `json:"family"`
	Version       string     `json:"version,omitempty"`
	VersionBucket string     `json:"versionBucket,omitempty"`
	Confidence    float64    `json:"confidence"`
	Evidence      []Evidence `json:"evidence,omitempty"`
}

// KnownVersion 报告是否探测到了具体版本。
func (m FormatMatch) KnownVersion() bool { return m.Version != "" }

// Limits 是单次探测/解码的资源上限。零值字段在 WithDefaults 后取首版默认值
// （Global Constraints：目录深 16、ZIP 10,000 项、输入 512 MiB、解压 1 GiB、单项 128 MiB、
// 纹理 4096²/64M 像素、骨骼 1024、stdout 8 MiB）。
type Limits struct {
	MaxDepth         int   `json:"maxDepth"`
	MaxZipEntries    int   `json:"maxZipEntries"`
	MaxArchiveBytes  int64 `json:"maxArchiveBytes"`
	MaxExtractBytes  int64 `json:"maxExtractBytes"`
	MaxEntryBytes    int64 `json:"maxEntryBytes"`
	MaxTextureEdge   int   `json:"maxTextureEdge"`
	MaxTexturePixels int64 `json:"maxTexturePixels"`
	MaxBones         int   `json:"maxBones"`
	MaxOutputBytes   int64 `json:"maxOutputBytes"`
}

// DefaultLimits 返回首版默认限制。
func DefaultLimits() Limits {
	return Limits{
		MaxDepth:         16,
		MaxZipEntries:    10000,
		MaxArchiveBytes:  512 << 20,
		MaxExtractBytes:  1 << 30,
		MaxEntryBytes:    128 << 20,
		MaxTextureEdge:   4096,
		MaxTexturePixels: 64 << 20,
		MaxBones:         1024,
		MaxOutputBytes:   8 << 20,
	}
}

// WithDefaults 用默认值填补未设置的字段；显式设置的值一律保留。
func (l Limits) WithDefaults() Limits {
	d := DefaultLimits()
	if l.MaxDepth <= 0 {
		l.MaxDepth = d.MaxDepth
	}
	if l.MaxZipEntries <= 0 {
		l.MaxZipEntries = d.MaxZipEntries
	}
	if l.MaxArchiveBytes <= 0 {
		l.MaxArchiveBytes = d.MaxArchiveBytes
	}
	if l.MaxExtractBytes <= 0 {
		l.MaxExtractBytes = d.MaxExtractBytes
	}
	if l.MaxEntryBytes <= 0 {
		l.MaxEntryBytes = d.MaxEntryBytes
	}
	if l.MaxTextureEdge <= 0 {
		l.MaxTextureEdge = d.MaxTextureEdge
	}
	if l.MaxTexturePixels <= 0 {
		l.MaxTexturePixels = d.MaxTexturePixels
	}
	if l.MaxBones <= 0 {
		l.MaxBones = d.MaxBones
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = d.MaxOutputBytes
	}
	return l
}

// Entry 是容器内的一个文件条目，路径相对包根，斜杠分隔。
type Entry struct {
	RelPath   string `json:"relPath"`
	Dir       bool   `json:"dir,omitempty"`
	SizeBytes int64  `json:"sizeBytes"`
}

// BoundedSource 是探测可用的有界只读视图：不暴露任意路径，只按相对路径读取。
type BoundedSource interface {
	// Kind 返回调用方登记的容器类型（只是线索，探测以内容为准）。
	Kind() domain.FileKind
	// ReadHead 读取容器开头的 n 字节（目录返回 nil）。
	ReadHead(ctx context.Context, n int64) ([]byte, error)
	// List 返回条目列表（相对包根），超过 maxEntries 或超过 maxDepth 返回 quota 错误。
	List(ctx context.Context, maxEntries, maxDepth int) ([]Entry, error)
	// Read 有界读取单个条目；超过 maxBytes 返回 quota 错误。
	Read(ctx context.Context, relPath string, maxBytes int64) ([]byte, error)
}

// SourceSnapshot 是已物化的只读输入快照。Path 由扫描器用受信根句柄构造，
// 绝不来自请求体；Digest 是文件 SHA-256 或目录条目摘要。
type SourceSnapshot struct {
	Path   string          `json:"path"`
	Kind   domain.FileKind `json:"kind"`
	Digest string          `json:"digest,omitempty"`
}

// Resource 是一条已由主进程复核（长度 + sha256）的资源。
type Resource struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	MediaType string `json:"mediaType"`
	RelPath   string `json:"relPath"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
	// AbsPath 是 outputDir 内的绝对路径，仅供主进程读回；不进 IR、不进 HTTP。
	AbsPath string `json:"-"`
}

// ResourceKinds 是 manifest 允许的资源种类。
const (
	ResourceKindTexture = "texture"
	ResourceKindModel   = "model"
)

// DecodeResult 是解码结果：中间模型 + 已复核资源清单 + 结构化诊断。
// IR 由 preview.Normalize 从 Model 归一生成（适配器不承担展示语义决策）。
type DecodeResult struct {
	Match        FormatMatch          `json:"match"`
	Capabilities domain.CapabilitySet `json:"capabilities"`
	Model        *RawModel            `json:"model,omitempty"`
	Resources    []Resource           `json:"resources,omitempty"`
	Diagnostics  []domain.Diagnostic  `json:"diagnostics,omitempty"`
	// StageDir 是本次解码的专用暂存目录（主进程创建并独占）。
	StageDir string `json:"-"`
}

// ---------------------------------------------------------------------------
// 中间模型：格式中立的解析产物，坐标/单位尚未归一（归一在 preview）。
// ---------------------------------------------------------------------------

// Vec3 是三维向量。
type Vec3 [3]float64

// Vec2 是二维向量（UV 起点等）。
type Vec2 [2]float64

// LoopMode 是动画循环语义。
type LoopMode string

const (
	LoopOnce LoopMode = "once"
	LoopLoop LoopMode = "loop"
	LoopHold LoopMode = "hold"
)

// RawBone 是骨骼：名字、父名与 bind pose pivot（模型单位）。
type RawBone struct {
	ID       string `json:"id"`
	Parent   string `json:"parent,omitempty"`
	Pivot    Vec3   `json:"pivot"`
	Rotation Vec3   `json:"rotation,omitempty"`
}

// RawCube 是一个立方体部件，坐标以骨骼 pivot 为基准（模型单位）。
type RawCube struct {
	ID        string  `json:"id"`
	BoneID    string  `json:"boneId"`
	TextureID string  `json:"textureId,omitempty"`
	Origin    Vec3    `json:"origin"`
	Size      Vec3    `json:"size"`
	Pivot     Vec3    `json:"pivot,omitempty"`
	Rotation  Vec3    `json:"rotation,omitempty"`
	Inflate   float64 `json:"inflate,omitempty"`
	UV        Vec2    `json:"uv"`
	// Mirrored 记录源文件的 UV 镜像提示（IR 用 uvMirrored 锁定）。
	Mirrored bool `json:"mirrored,omitempty"`
}

// RawTexture 是纹理资源；Data 只在 worker 进程内使用，不进协议。
type RawTexture struct {
	ID        string `json:"id"`
	RelPath   string `json:"relPath"`
	MediaType string `json:"mediaType"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
	Data      []byte `json:"-"`
}

// RawKeyframe 是单通道关键帧：时间秒、值、曲线类型。
type RawKeyframe struct {
	T     float64 `json:"t"`
	V     Vec3    `json:"v"`
	Curve string  `json:"curve,omitempty"`
}

// RawBoneTrack 是单骨骼的三通道关键帧（动画源单位：度、模型单位）。
type RawBoneTrack struct {
	BoneID   string        `json:"boneId"`
	Position []RawKeyframe `json:"position,omitempty"`
	Rotation []RawKeyframe `json:"rotation,omitempty"`
	Scale    []RawKeyframe `json:"scale,omitempty"`
}

// RawAnimation 是一段动画。
type RawAnimation struct {
	ID        string         `json:"id"`
	LengthSec float64        `json:"lengthSec"`
	Loop      LoopMode       `json:"loop"`
	Tracks    []RawBoneTrack `json:"tracks,omitempty"`
}

// RawAction 是轮盘动作（与 IR WheelAction 一一对应）。
type RawAction struct {
	Kind      string   `json:"kind"`
	ClipID    string   `json:"clipId,omitempty"`
	MenuID    string   `json:"menuId,omitempty"`
	SettingID string   `json:"settingId,omitempty"`
	ValueType string   `json:"valueType,omitempty"`
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
	Reason    string   `json:"reasonCode,omitempty"`
}

// RawMenuItem 是轮盘槽位。
type RawMenuItem struct {
	Label  string    `json:"label"`
	Slot   int       `json:"slot"`
	Action RawAction `json:"action"`
}

// RawMenu 是一个轮盘菜单。
type RawMenu struct {
	ID    string        `json:"id"`
	Label string        `json:"label,omitempty"`
	Items []RawMenuItem `json:"items"`
}

// RawModel 是包内容的结构化中间模型。
type RawModel struct {
	Match         FormatMatch          `json:"match"`
	GeometryID    string               `json:"geometryId,omitempty"`
	TextureWidth  int                  `json:"textureWidth"`
	TextureHeight int                  `json:"textureHeight"`
	Bones         []RawBone            `json:"bones"`
	Cubes         []RawCube            `json:"cubes"`
	Textures      []RawTexture         `json:"textures"`
	Animations    []RawAnimation       `json:"animations"`
	Menus         []RawMenu            `json:"menus,omitempty"`
	Diagnostics   []domain.Diagnostic  `json:"diagnostics,omitempty"`
	Capabilities  domain.CapabilitySet `json:"capabilities"`
}

// ExtraAnimationButton 是清单里的**配置按钮**（M3 轮盘扩展）。
//
// 语义（设计稿 §6）：点击只改预览的局部状态，不播放动画、不触达游戏逻辑；
// 因此 IR 里落成 WheelAction{kind:"setting"}，浏览器侧只做本地开关。
//
// 支持的子集（M3 承诺范围，超出部分标 unsupported 并给原因码）：
//   - value_type = "bool"：布尔开关（min/max 忽略）
//   - value_type = "number"：有界数值，必须给 min/max 且 min <= max
//
// 冻结契约：字段名与清单 JSON 键对齐，改动需同步文档与 IR 测试。
type ExtraAnimationButton struct {
	Name      string   `json:"name"`
	Key       string   `json:"key"`
	ValueType string   `json:"value_type"`
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
}

// 轮盘里的保留标签：点击后返回上一级菜单。
const RouletteReturnLabel = "#return"

// 轮盘子菜单的最大嵌套深度（超出即降级为 unsupported，避免深层递归解析）。
const MaxRouletteDepth = 3
