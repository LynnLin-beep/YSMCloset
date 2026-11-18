//go:build !linux && !windows

package platform

import "runtime"

// Probe 在未验证平台上保守返回：不具备隔离能力，解码路径必须关闭。
func Probe() Sandbox {
	return Sandbox{
		RLimits:         false,
		ProcessTreeKill: false,
		Reason:          "unsupported platform for sandboxed decoding: " + runtime.GOOS,
	}
}
