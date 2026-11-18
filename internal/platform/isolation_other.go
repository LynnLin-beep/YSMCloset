//go:build !linux

package platform

// MaybeRunIsolationProbe 在非 Linux 平台是空操作：这些平台不支持本项目的隔离机制。
func MaybeRunIsolationProbe() {}

// VerifyIsolation 在非 Linux 平台恒为 false：本项目只在 Linux 上实现了名字空间隔离。
func VerifyIsolation() (bool, string) {
	return false, "namespace isolation is only implemented on Linux"
}
