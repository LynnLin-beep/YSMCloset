//go:build linux

package platform

import (
	"os"
	"strconv"
	"strings"
)

// Probe 检测 Linux 上的实际隔离能力。
//
// 判定依据（可被测试注入文件系统根）：
//   - user namespace：/proc/sys/user/max_user_namespaces > 0，
//     且（若存在）/proc/sys/kernel/unprivileged_userns_clone == 1
//   - 身份隔离：当前进程能 setuid 到非特权用户（euid==0 时成立）
//   - 网络隔离：user namespace 可用即视为可用（netns 随 userns 创建）
//   - rlimit：Linux 恒可（prlimit/setrlimit）
//   - 进程树终止：setpgid + kill(-pgid)
func Probe() Sandbox {
	return probeAt("/proc/sys")
}

// probeAt 便于测试用临时目录模拟 /proc/sys 内容。
func probeAt(sysRoot string) Sandbox {
	s := Sandbox{
		RLimits:         true,
		ProcessTreeKill: true,
	}

	maxUserNS, okNS := readInt(sysRoot + "/user/max_user_namespaces")
	cloneAllowed := true
	if v, ok := readInt(sysRoot + "/kernel/unprivileged_userns_clone"); ok {
		cloneAllowed = v > 0
	}
	s.UserNamespaces = okNS && maxUserNS > 0 && cloneAllowed
	s.NetworkIsolation = s.UserNamespaces

	// 只有 root 才能降权到独立非特权身份；普通用户运行的服务无法再降权。
	s.IdentityDrop = os.Geteuid() == 0

	var reasons []string
	if !s.UserNamespaces {
		reasons = append(reasons, "user namespaces unavailable (unprivileged_userns_clone/max_user_namespaces)")
	}
	if !s.IdentityDrop {
		reasons = append(reasons, "cannot drop privileges to an unprivileged identity (not running as root)")
	}
	if len(reasons) > 0 {
		s.Reason = strings.Join(reasons, "; ")
	}
	return s
}

// readInt 读取单个整数文件；文件不存在或不可解析返回 ok=false。
func readInt(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return v, true
}
