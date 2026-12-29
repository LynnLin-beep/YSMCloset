package formats

import (
	"context"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// DecodeTrusted 在**管理员显式声明的可信根**上执行解码。
//
// 背景：设计稿 §5.3 要求不可信输入必须在受限沙箱内解码，达不到隔离就停用该路径。
// 本机（以及多数受管容器）无法创建 user namespace，因此引入「可信根」这条合规出口：
// 管理员通过 PATCH /admin/roots/{id} 声明某个根的内容可信（自建或已审核资产），
// 该根允许在无沙箱环境下解码；未声明的根仍然只做索引。
//
// 与 Decode 的差别只有两点：
//  1. 跳过「沙箱能力」门控（由调用方保证 root.Trusted 为真且已写审计）；
//  2. 结果强制附带 TRUSTED_DECODE_WITHOUT_SANDBOX 诊断，使风险在 UI/审计中可见。
//
// 其它一切照旧：同样的 worker 协议、同样的路径/长度/摘要复核、同样的资源上限。
func (r *Registry) DecodeTrusted(ctx context.Context, snap SourceSnapshot, lim Limits) (DecodeResult, error) {
	reason := "decode allowed for operator-trusted root; no OS-level isolation available"
	if allowed, why := r.DecodeAllowed(); allowed {
		// 沙箱可用时无需走担保路径，保持最严格的执行方式。
		return r.decode(ctx, snap, clampLimits(lim.WithDefaults(), r.limits), nil)
	} else if why != "" {
		reason = "operator-trusted root, sandbox unavailable: " + why
	}
	return r.decode(ctx, snap, clampLimits(lim.WithDefaults(), r.limits), []domain.Diagnostic{
		{Code: CodeTrustedDecodeNoSandbox, Message: reason},
	})
}
