//go:build windows

package formats

import (
	"os/exec"
)

// setProcAttr 在 Windows 上不必设置进程组：Job Object 尚未实现（M0 记录为未验证）。
func setProcAttr(cmd *exec.Cmd) {}

// killTree 只能直接终止子进程；Job Object 的进程树终止属于后续里程碑。
func killTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
