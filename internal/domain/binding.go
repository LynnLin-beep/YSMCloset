package domain

import "time"

// PreviewBinding 把「不可解码的原包来源」绑定到「明文预览来源」。
//
// 设计稿 §5.2 的口径：
//   - 绑定针对**确切内容摘要与版本**，原包内容变化即失效；
//   - 预览源是独立来源，需各自验权与审核；
//   - 绑定不提升原包的能力（原包仍按 index-only 展示），只是为预览提供合法来源。
type PreviewBinding struct {
	ID              string   `json:"id"`
	PackageSourceID SourceID `json:"packageSourceId"`
	PlainSourceID   SourceID `json:"plainSourceId"`
	// PackageDigest 是绑定生效所需的原包摘要；与实际摘要不符即视为失效。
	PackageDigest string `json:"packageDigest"`
	// PackageVersion 是绑定声明的原包版本（可为空表示未声明，不猜）。
	PackageVersion string     `json:"packageVersion,omitempty"`
	CreatedBy      UserID     `json:"createdBy"`
	CreatedAt      time.Time  `json:"createdAt"`
	InvalidatedAt  *time.Time `json:"invalidatedAt,omitempty"`
	InvalidReason  string     `json:"invalidReason,omitempty"`
}

// Active 报告绑定当前是否有效。
func (b PreviewBinding) Active() bool { return b.InvalidatedAt == nil }
