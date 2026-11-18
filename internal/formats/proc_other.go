//go:build !unix && !windows

package formats

import "os/exec"

// setProcAttr 在未验证平台上不做设置。
func setProcAttr(cmd *exec.Cmd) {}

// killTree 在未验证平台上只能终止子进程。
func killTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
