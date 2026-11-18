//go:build unix

package formats

import (
	"os/exec"
	"syscall"
)

// setProcAttr 把 worker 放进独立进程组，便于终止整棵进程树（含孙进程）。
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killTree 向进程组发送 SIGKILL；拿不到组长时退回单进程终止。
func killTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err == nil {
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err == nil {
			return
		}
	}
	_ = cmd.Process.Kill()
}
