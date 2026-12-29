// Package platform 封装 Windows / Linux 差异：沙箱能力探测、进程限制、进程树终止。
//
// 设计稿 §5.3 与 §9 M0 的口径：隔离能力必须**实测**，不能假定。
// 达不到目标隔离时，不可信解码路径必须默认关闭（fail-closed），只保留探测与索引。
package platform

import (
	"fmt"
	"runtime"
)

// Sandbox 描述当前平台实际可用的隔离能力。零值表示全部不可用。
type Sandbox struct {
	// UserNamespaces：可否用独立 user namespace 限制挂载与网络。
	UserNamespaces bool
	// IdentityDrop：可否以独立（无特权）身份运行子进程。
	IdentityDrop bool
	// NetworkIsolation：可否阻断子进程的外部网络。
	NetworkIsolation bool
	// RLimits：可否对子进程施加 CPU/内存/文件大小限制。
	RLimits bool
	// ProcessTreeKill：能否终止整棵进程树（含孙进程）。
	ProcessTreeKill bool
	// JobObject：Windows Job Object 可用（只约束资源，不等同文件与网络隔离）。
	JobObject bool
	// Reason 说明不满足隔离要求的具体原因，用于诊断与日志。
	Reason string
}

// CanSandbox 报告是否允许运行不可信解码。
//
// 要求（设计稿 §5.3）：至少具备 资源限制 + 进程树终止 + （网络隔离或身份隔离之一）。
// 只满足资源限制（例如仅有 Windows Job Object）不足以放行。
func (s Sandbox) CanSandbox() bool {
	if !s.RLimits || !s.ProcessTreeKill {
		return false
	}
	return s.NetworkIsolation || s.IdentityDrop || s.UserNamespaces
}

// sandboxLauncherImplemented 表示本项目是否已经**实现并验证**受限启动器
// （userns + netns + rlimit 的实际应用）。M0/M1 阶段为 false：能力探测通过也不放行，
// 因为「内核支持」不等于「我们确实隔离了」。
//
// M2 实现启动器并补上真实越权测试后才允许改为 true（设计稿 §5.3、§9 M0 验收）。
const sandboxLauncherImplemented = false

// DecodeAllowed 是**产品级**门控：是否允许运行不可信解码，以及不允许时的稳定原因码。
//
// 与 CanSandbox 的区别：CanSandbox 只算能力，DecodeAllowed 还要求启动器已实现并验证。
func DecodeAllowed(s Sandbox) (bool, string) {
	if !sandboxLauncherImplemented {
		return false, UntrustedDecodeReason + ": sandboxed launcher not implemented in this milestone (index-only)"
	}
	if !s.CanSandbox() {
		reason := s.Reason
		if reason == "" {
			reason = "insufficient isolation capability"
		}
		return false, UntrustedDecodeReason + ": " + reason
	}
	return true, ""
}

// String 输出一行诊断，便于 `ysmcloset doctor` 与启动日志。
func (s Sandbox) String() string {
	return fmt.Sprintf("goos=%s userns=%t identityDrop=%t netIsolation=%t rlimits=%t treeKill=%t jobObject=%t canSandbox=%t",
		runtime.GOOS, s.UserNamespaces, s.IdentityDrop, s.NetworkIsolation,
		s.RLimits, s.ProcessTreeKill, s.JobObject, s.CanSandbox())
}

// UntrustedDecodeReason 是 decode 被关闭时对外暴露的稳定诊断码。
const UntrustedDecodeReason = "UNTRUSTED_DECODE_DISABLED"

// Limits 是单个解析 worker 的资源上限（Global Constraints 的默认值）。
type Limits struct {
	MaxMemoryBytes int64
	MaxCPU         int64 // 秒；与 wall-clock 超时配合使用
	MaxOutputBytes int64
	MaxOpenFiles   uint64
	TimeoutSeconds int
}

// DefaultLimits 返回首版默认限制：512 MiB / 30 秒 / 8 MiB stdout。
func DefaultLimits() Limits {
	return Limits{
		MaxMemoryBytes: 512 << 20,
		MaxCPU:         30,
		MaxOutputBytes: 8 << 20,
		MaxOpenFiles:   256,
		TimeoutSeconds: 30,
	}
}
