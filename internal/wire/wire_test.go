package wire

import (
	"path/filepath"
	"testing"
)

// TestWorkerCandidatesIncludeWindowsExe 锁定 worker 的候选文件名。
//
// 只试 "ymm-worker" 会让 Windows 同目录查找永远失败（服务能起、预览全 404，很难定位），
// 因此候选里必须同时有 .exe。这里只断言「顺序 + 文件名」，不假设路径分隔符
// （测试在 Linux 上跑，用 Windows 路径字面量会被 filepath.Join 规范化）。
func TestWorkerCandidatesIncludeWindowsExe(t *testing.T) {
	dir := t.TempDir()
	got := workerCandidates(dir)
	want := []string{
		filepath.Join(dir, "ymm-worker"),
		filepath.Join(dir, "ymm-worker.exe"),
	}
	if len(got) != len(want) {
		t.Fatalf("candidates=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidate[%d]=%q want %q", i, got[i], want[i])
		}
	}
}

// TestBackendSelection 覆盖存储后端选择规则（DSN 优先、其次 SQLite、都没有则空）。
func TestBackendSelection(t *testing.T) {
	cases := []struct {
		name string
		opts Options
		want Backend
	}{
		{"dsn only", Options{DSN: "u:p@unix(/s)/d"}, BackendMariaDB},
		{"sqlite only", Options{SQLitePath: filepath.Join("tmp", "x.db")}, BackendSQLite},
		{"both prefers mariadb", Options{DSN: "u:p@unix(/s)/d", SQLitePath: "x.db"}, BackendMariaDB},
		{"neither", Options{}, Backend("")},
		{"whitespace dsn", Options{DSN: "   "}, Backend("")},
	}
	for _, c := range cases {
		if got := c.opts.Backend(); got != c.want {
			t.Fatalf("%s: Backend()=%q want %q", c.name, got, c.want)
		}
	}
}

// TestOpenStoreRequiresBackend 确保未配置后端时给出可操作的错误（而不是空指针或隐式回退）。
func TestOpenStoreRequiresBackend(t *testing.T) {
	if _, err := openStore(Options{}); err == nil {
		t.Fatal("openStore 在没有后端时应报错")
	}
}
