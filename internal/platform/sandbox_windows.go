//go:build windows

package platform

// Probe 检测 Windows 上的实际隔离能力。
//
// 结论（设计稿 §5.3）：Windows 首版只有 Job Object，可约束资源与进程树，
// 但不提供文件系统与网络隔离，因此 CanSandbox() 恒为 false ——
// 不可信解码默认关闭，只保留探测与索引。要达到放行标准需要 AppContainer
// 或独立受限身份，属于后续里程碑，不在 M0/M1 承诺内。
func Probe() Sandbox {
	return Sandbox{
		RLimits:          true, // Job Object 的内存/CPU 限制
		ProcessTreeKill:  true, // Job Object 可终止整棵进程树
		JobObject:        true,
		NetworkIsolation: false,
		IdentityDrop:     false,
		Reason:           "Windows Job Object only constrains resources; no filesystem/network isolation (AppContainer not implemented)",
	}
}
