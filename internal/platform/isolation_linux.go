//go:build linux

package platform

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// 隔离探测：读 /proc/sys 只能说明内核**声称**支持，必须真正 fork 一次才算数。
//
// 本环境实测：/proc/sys/user/max_user_namespaces > 0，但 CLONE_NEWUSER 被容器安全策略
// 拒绝（operation not permitted）。若只看内核参数就会误判为「可沙箱」，因此这里以
// 实际 clone 结果为准（fail-closed）。
const isolationProbeEnv = "YSMCLOSET_ISOLATION_PROBE"

var (
	isolationOnce   sync.Once
	isolationOK     bool
	isolationReason string
)

// verifyUserNamespaces 通过 fork 自身并带 CLONE_NEWUSER|CLONE_NEWNET 做实测。
//
// 子进程（SameBinary + 环境变量）会验证「新网络命名空间无外网」后以退出码表达结论。
func verifyUserNamespaces() (bool, string) {
	exe, err := os.Executable()
	if err != nil {
		return false, "cannot resolve own executable: " + err.Error()
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), isolationProbeEnv+"=1")
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		GidMappingsEnableSetgroups: true,
	}
	if err := cmd.Run(); err != nil {
		return false, "user/net namespaces unusable: " + err.Error()
	}
	return true, ""
}

// MaybeRunIsolationProbe 在子进程分支里执行隔离自检并直接退出。
//
// 必须在 main 的最开始调用：当自身以 YSMCLOSET_ISOLATION_PROBE=1 被 fork 时，
// 它只验证「新命名空间内无法连外网」，用退出码把结论回传给父进程。
func MaybeRunIsolationProbe() {
	if os.Getenv(isolationProbeEnv) != "1" {
		return
	}
	os.Exit(runIsolationSelfCheck())
}

// runIsolationSelfCheck 返回 0 表示隔离成立、1 表示不成立。
func runIsolationSelfCheck() int {
	// 1) 网络：新 netns 只有 loopback，连外部地址必须失败。
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	conn, err := d.Dial("tcp", "1.1.1.1:80")
	if err == nil {
		_ = conn.Close()
		fmt.Fprintln(os.Stderr, "isolation probe: external connect unexpectedly succeeded")
		return 1
	}
	// 2) 不能只靠超时判断：必须确认是「无路由/不可达」这类确定性失败。
	if !isUnreachable(err) {
		fmt.Fprintf(os.Stderr, "isolation probe: unexpected dial error %v\n", err)
		return 1
	}
	return 0
}

// isUnreachable 判断拨号错误是否属于「网络不可达」，而非 DNS 超时之类的软失败。
func isUnreachable(err error) bool {
	var opErr *net.OpError
	if !asOpError(err, &opErr) {
		return false
	}
	var sysErr *os.SyscallError
	if !asSyscallError(opErr.Err, &sysErr) {
		return false
	}
	return sysErr.Err == syscall.ENETUNREACH || sysErr.Err == syscall.EHOSTUNREACH || sysErr.Err == syscall.EPERM
}

func asOpError(err error, target **net.OpError) bool {
	if v, ok := err.(*net.OpError); ok {
		*target = v
		return true
	}
	return false
}

func asSyscallError(err error, target **os.SyscallError) bool {
	if v, ok := err.(*os.SyscallError); ok {
		*target = v
		return true
	}
	return false
}

// VerifyIsolation 返回隔离机制在本机是否真的可用（结果缓存，只 fork 一次）。
func VerifyIsolation() (bool, string) {
	isolationOnce.Do(func() {
		isolationOK, isolationReason = verifyUserNamespaces()
	})
	return isolationOK, isolationReason
}
