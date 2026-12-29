package wire

import (
	"path/filepath"
	"testing"
	"time"
)

// TestWorkerCandidatesIncludeWindowsExe 锁定 worker 的候选文件名。
//
// 只试 "ysmcloset-worker" 会让 Windows 同目录查找永远失败（服务能起、预览全 404，很难定位），
// 因此候选里必须同时有 .exe。这里只断言「顺序 + 文件名」，不假设路径分隔符
// （测试在 Linux 上跑，用 Windows 路径字面量会被 filepath.Join 规范化）。
func TestWorkerCandidatesIncludeWindowsExe(t *testing.T) {
	dir := t.TempDir()
	got := workerCandidates(dir)
	want := []string{
		filepath.Join(dir, "ysmcloset-worker"),
		filepath.Join(dir, "ysmcloset-worker.exe"),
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

// TestEnvFlag 锁定布尔环境变量的解析口径：只承认文档承诺的四种真值。
//
// 多认写法（t/T/TRUE/0）会让"我明明配了 on 为什么没生效/关不掉"变成猜谜，
// 这正是部署期开关最容易出的运维事故。
func TestEnvFlag(t *testing.T) {
	cases := map[string]bool{
		"1": true, "true": true, "TRUE": true, " on ": true, "yes": true, "Yes": true,
		"0": false, "false": false, "off": false, "": false, "enabled": false, "2": false,
	}
	for raw, want := range cases {
		t.Setenv("YSMCLOSET_TEST_ENV_FLAG", raw)
		if got := envFlag("YSMCLOSET_TEST_ENV_FLAG"); got != want {
			t.Fatalf("envFlag(%q) = %v, want %v", raw, got, want)
		}
	}
	if envFlag("YSMCLOSET_TEST_ENV_FLAG_UNSET") {
		t.Fatal("未设置应视为关闭（fail-closed）")
	}
}

// TestEnvBytes 锁定字节数解析：只接受正整数，非法值回落 0（由 app.Config 归一成默认上限）。
func TestEnvBytes(t *testing.T) {
	cases := map[string]int64{
		"": 0, "0": 0, "-1": 0, "abc": 0, "1048576": 1048576, " 2048 ": 2048, "1.5": 0,
	}
	for raw, want := range cases {
		t.Setenv("YSMCLOSET_TEST_ENV_BYTES", raw)
		if got := envBytes("YSMCLOSET_TEST_ENV_BYTES"); got != want {
			t.Fatalf("envBytes(%q) = %d, want %d", raw, got, want)
		}
	}
}

// TestFirstPositive 锁定"显式参数 > 环境变量 > 默认"的取舍只剩一个正数。
func TestFirstPositive(t *testing.T) {
	cases := []struct {
		in   []int64
		want int64
	}{
		{[]int64{5, 9}, 5},
		{[]int64{0, 9}, 9},
		{[]int64{-1, 0}, 0},
		{nil, 0},
	}
	for _, c := range cases {
		if got := firstPositive(c.in...); got != c.want {
			t.Fatalf("firstPositive(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestPackageTempDirUnderDataDir 锁定临时 zip 落在 <data-dir>/tmp（设计稿 §6）。
//
// 落到系统 /tmp 会在 tmpfs 部署上把 512 MiB 的包塞进内存，而且备份/清理策略看不到它。
func TestPackageTempDirUnderDataDir(t *testing.T) {
	dataDir := filepath.Join("srv", "ysmcloset")
	if got, want := PackageTempDir(dataDir), filepath.Join(dataDir, "tmp"); got != want {
		t.Fatalf("PackageTempDir = %q, want %q", got, want)
	}
}

// TestJobTimeout 钉住 YSMCLOSET_JOB_TIMEOUT 的解析口径。
//
// 三条边界值得单独钉：写错（非法值）必须**回落默认并保持保护开启**（一个手误不该把队列
// 变成无上限）、`0`/`off` 明确表示"不设上限"（与"没设置"不同），以及纯秒数写法
// （运维文档里写 600 与 10m 的意图一样）。
func TestJobTimeout(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Duration
		why  string
	}{
		{"", defaultJobTimeout, "未设置：默认 30m"},
		{"10m", 10 * time.Minute, "Go 时长写法"},
		{"600", 10 * time.Minute, "纯秒数写法"},
		{"0", 0, "显式关闭"},
		{"off", 0, "显式关闭（别名）"},
		{"none", 0, "显式关闭（别名）"},
		{"-5m", 0, "非正时长按关闭处理"},
		{"banana", defaultJobTimeout, "非法值回落默认、保护不关"},
	}
	for _, c := range cases {
		t.Setenv("YSMCLOSET_JOB_TIMEOUT", c.raw)
		if got := JobTimeout(); got != c.want {
			t.Fatalf("YSMCLOSET_JOB_TIMEOUT=%q → %v，want %v（%s）", c.raw, got, c.want, c.why)
		}
	}
}
