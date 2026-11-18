//go:build linux

package platform

import (
	"os"
	"strconv"
	"strings"
)

// verifier 可被测试替换，用来隔离「内核声称支持」与「实际可用」两层判断。
var verifier = VerifyIsolation

// Probe 检测 Linux 上的实际隔离能力。
//
// 判定分两层：
//  1. 能力层（读 /proc/sys）：内核是否声称支持 user namespace；
//  2. 实测层（fork 子进程带 CLONE_NEWUSER|CLONE_NEWNET）：本机是否**真的**能创建。
//
// 只有两层都通过才认为可沙箱。本机实测：能力层通过、实测层被容器安全策略拒绝（EPERM），
// 因此 Probe 现在诚实地报告 userns=false（旧实现只看 /proc/sys 会误报可用）。
func Probe() Sandbox {
	s := probeAt("/proc/sys")
	if s.UserNamespaces {
		if ok, reason := verifier(); !ok {
			s.UserNamespaces = false
			s.NetworkIsolation = false
			s.Reason = joinReason(s.Reason, reason)
		}
	} else {
		s.Reason = joinReason(s.Reason, "user namespaces unavailable (unprivileged_userns_clone/max_user_namespaces)")
	}
	return s
}

// probeAt 只做能力层判断（不 fork、无副作用），便于测试用临时目录模拟 /proc/sys。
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
	if !s.IdentityDrop {
		s.Reason = joinReason(s.Reason, "cannot drop privileges to an unprivileged identity (not running as root)")
	}
	return s
}

// joinReason 拼接诊断原因，去重且保持顺序。
func joinReason(have, add string) string {
	if add == "" {
		return have
	}
	if have == "" {
		return add
	}
	for _, part := range strings.Split(have, "; ") {
		if part == add {
			return have
		}
	}
	return have + "; " + add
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
