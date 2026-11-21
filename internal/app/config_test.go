package app

// 本文件测配置默认值的行为（不是常量等于自身那种空断言）：
//   - 默认上限是 512 MiB；
//   - 未配置/非法值时 packageLimit() 回落到默认值，而不是退化成 0。
//
// 不依赖持久层：packageLimit 被抽成 Config 的方法，正是为了不必为一条默认值
// 断言搭假 Store/Authenticator。

import "testing"

func TestPackageLimitDefault(t *testing.T) {
	if defaultPackageMaxBytes != 512<<20 {
		t.Fatalf("defaultPackageMaxBytes = %d, want %d (512 MiB)", defaultPackageMaxBytes, int64(512)<<20)
	}

	// 零值 Config（"忘了配置"）与显式默认配置都必须给出 512 MiB。
	// 若这里退化到 0，下载用例会把每个包都判成超限并返回 413。
	if got := (Config{}).packageLimit(); got != defaultPackageMaxBytes {
		t.Fatalf("zero Config.packageLimit() = %d, want %d", got, defaultPackageMaxBytes)
	}
	if got := DefaultConfig().packageLimit(); got != defaultPackageMaxBytes {
		t.Fatalf("DefaultConfig().packageLimit() = %d, want %d", got, defaultPackageMaxBytes)
	}

	// 显式配置必须原样生效（不能被默认值覆盖）。
	const custom int64 = 1 << 20
	if got := (Config{PackageMaxBytes: custom}).packageLimit(); got != custom {
		t.Fatalf("custom packageLimit() = %d, want %d", got, custom)
	}

	// 负值是非法配置，按未配置处理（而不是把上限压成负数）。
	if got := (Config{PackageMaxBytes: -1}).packageLimit(); got != defaultPackageMaxBytes {
		t.Fatalf("negative packageLimit() = %d, want %d", got, defaultPackageMaxBytes)
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.SessionTTL.Hours() != 12 {
		t.Fatalf("SessionTTL = %v, want 12h", cfg.SessionTTL)
	}
	if cfg.BulkTagLimit != 100 {
		t.Fatalf("BulkTagLimit = %d, want 100", cfg.BulkTagLimit)
	}
	// 原包下载默认关闭：fail-closed，不配置就不提供下载（设计稿 §6）。
	if cfg.AllowPackageDownload {
		t.Fatalf("AllowPackageDownload = true, want false（默认关闭，fail-closed）")
	}
	if cfg.PackageMaxBytes != defaultPackageMaxBytes {
		t.Fatalf("PackageMaxBytes = %d, want %d", cfg.PackageMaxBytes, defaultPackageMaxBytes)
	}
}
