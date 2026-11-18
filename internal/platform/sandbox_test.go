package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCanSandboxRequiresNetworkOrIdentity 覆盖放行判据：
// 只有资源限制 + 进程树终止不足以放行不可信解码（设计稿 §5.3）。
func TestCanSandboxRequiresNetworkOrIdentity(t *testing.T) {
	cases := []struct {
		name  string
		s     Sandbox
		allow bool
	}{
		{"empty", Sandbox{}, false},
		{"resource-only", Sandbox{RLimits: true, ProcessTreeKill: true}, false},
		{"job-object-only", Sandbox{RLimits: true, ProcessTreeKill: true, JobObject: true}, false},
		{"net-isolated", Sandbox{RLimits: true, ProcessTreeKill: true, NetworkIsolation: true}, true},
		{"identity-dropped", Sandbox{RLimits: true, ProcessTreeKill: true, IdentityDrop: true}, true},
		{"userns", Sandbox{RLimits: true, ProcessTreeKill: true, UserNamespaces: true}, true},
		{"no-tree-kill", Sandbox{RLimits: true, NetworkIsolation: true}, false},
	}
	for _, c := range cases {
		if got := c.s.CanSandbox(); got != c.allow {
			t.Fatalf("%s: CanSandbox()=%t want %t", c.name, got, c.allow)
		}
	}
}

// TestProbeAtRejectsZeroNamespaces 覆盖「userns 上限为 0」的容器环境。
func TestProbeAtRejectsZeroNamespaces(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "user", "max_user_namespaces"), "0\n")
	writeFile(t, filepath.Join(root, "kernel", "unprivileged_userns_clone"), "0\n")

	s := probeAt(root)
	if s.UserNamespaces {
		t.Fatal("expected UserNamespaces=false when max_user_namespaces=0")
	}
	if s.NetworkIsolation {
		t.Fatal("expected NetworkIsolation=false when userns unavailable")
	}
	if s.Reason == "" {
		t.Fatal("expected a diagnostic reason")
	}
}

// TestProbeAtAcceptsEnabledNamespaces 覆盖可用的 userns 主机。
func TestProbeAtAcceptsEnabledNamespaces(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "user", "max_user_namespaces"), "15000\n")
	writeFile(t, filepath.Join(root, "kernel", "unprivileged_userns_clone"), "1\n")

	s := probeAt(root)
	if !s.UserNamespaces || !s.NetworkIsolation {
		t.Fatalf("expected userns/netns available, got %s", s.String())
	}
}

// TestProbeAtMissingProcFiles 覆盖 /proc 不可读（受限容器）时的保守行为。
func TestProbeAtMissingProcFiles(t *testing.T) {
	s := probeAt(t.TempDir())
	if s.UserNamespaces {
		t.Fatal("expected UserNamespaces=false when /proc files are missing")
	}
}

// TestDefaultLimitsMatchGlobalConstraints 锁定默认限制值，防止静默漂移。
func TestDefaultLimitsMatchGlobalConstraints(t *testing.T) {
	l := DefaultLimits()
	if l.MaxMemoryBytes != 512<<20 {
		t.Fatalf("MaxMemoryBytes=%d want 512 MiB", l.MaxMemoryBytes)
	}
	if l.TimeoutSeconds != 30 {
		t.Fatalf("TimeoutSeconds=%d want 30", l.TimeoutSeconds)
	}
	if l.MaxOutputBytes != 8<<20 {
		t.Fatalf("MaxOutputBytes=%d want 8 MiB", l.MaxOutputBytes)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDecodeAllowedIsFailClosedToday 锁定 M0/M1 的产品口径：
// 即使内核报告 userns 可用，只要受限启动器尚未实现并验证，解码路径必须关闭。
func TestDecodeAllowedIsFailClosedToday(t *testing.T) {
	capable := Sandbox{RLimits: true, ProcessTreeKill: true, NetworkIsolation: true, UserNamespaces: true}
	allowed, reason := DecodeAllowed(capable)
	if allowed {
		t.Fatal("decode must stay disabled while sandboxed launcher is unimplemented")
	}
	if reason == "" || !strings.HasPrefix(reason, UntrustedDecodeReason) {
		t.Fatalf("unexpected reason %q", reason)
	}
}

// TestProbeRequiresIsolationVerification 覆盖「内核声称支持但实测被拒」的情形：
// 这正是本机的真实情况（/proc/sys 说支持，CLONE_NEWUSER 被容器安全策略拒绝）。
func TestProbeRequiresIsolationVerification(t *testing.T) {
	orig := verifier
	defer func() { verifier = orig }()
	verifier = func() (bool, string) { return false, "user/net namespaces unusable: operation not permitted" }

	s := Probe()
	if s.UserNamespaces || s.NetworkIsolation {
		t.Fatalf("probe must not claim isolation when verification fails: %s", s.String())
	}
	if s.CanSandbox() {
		t.Fatal("CanSandbox must be false when verification fails")
	}
	if !strings.Contains(s.Reason, "operation not permitted") {
		t.Fatalf("reason must carry the concrete failure, got %q", s.Reason)
	}
}

// TestProbeVerificationSuccessStillCannotRunDecode 确保「可沙箱」不等于「已放行」：
// M0/M1 里程碑的启动器尚未实现，DecodeAllowed 仍必须拒绝。
func TestProbeVerificationSuccessStillCannotRunDecode(t *testing.T) {
	orig := verifier
	defer func() { verifier = orig }()
	verifier = func() (bool, string) { return true, "" }

	s := Probe()
	if !s.CanSandbox() {
		t.Fatalf("expected CanSandbox with verified isolation: %s", s.String())
	}
	if allowed, reason := DecodeAllowed(s); allowed {
		t.Fatalf("decode must stay gated while launcher is unimplemented, reason=%q", reason)
	}
}
