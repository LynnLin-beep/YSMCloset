package app

// 本文件测配置默认值的行为（不是常量等于自身那种空断言）：
//   - 默认上限是 512 MiB；
//   - 未配置/非法值经 normalized() 回落到默认值，而不是退化成 0；
//   - DefaultConfig() 与 normalized() 的默认值不会分叉。
//
// 不依赖持久层：归一被抽成 Config.normalized() 纯函数，正是为了不必为这些断言
// 搭一整套假 Store/Authenticator/Catalog/Planner/Hasher。

import (
	"testing"
	"time"
)

func TestPackageLimitDefault(t *testing.T) {
	if defaultPackageMaxBytes != 512<<20 {
		t.Fatalf("defaultPackageMaxBytes = %d, want %d (512 MiB)", defaultPackageMaxBytes, int64(512)<<20)
	}

	// 零值 Config（"忘了配置"）与显式默认配置都必须给出 512 MiB。
	// 若这里退化到 0，下载用例会把每个包都判成超限并返回 413。
	if got := (Config{}).normalized().PackageMaxBytes; got != defaultPackageMaxBytes {
		t.Fatalf("zero Config normalized().PackageMaxBytes = %d, want %d", got, defaultPackageMaxBytes)
	}
	if got := DefaultConfig().PackageMaxBytes; got != defaultPackageMaxBytes {
		t.Fatalf("DefaultConfig().PackageMaxBytes = %d, want %d", got, defaultPackageMaxBytes)
	}
	// 归一必须是幂等的：二次归一再取默认值不应产生新值。
	if got := DefaultConfig().normalized().PackageMaxBytes; got != defaultPackageMaxBytes {
		t.Fatalf("normalized() 不是幂等: %d, want %d", got, defaultPackageMaxBytes)
	}

	// 显式配置必须原样生效（不能被默认值覆盖）。
	const custom int64 = 1 << 20
	if got := (Config{PackageMaxBytes: custom}).normalized().PackageMaxBytes; got != custom {
		t.Fatalf("custom normalized().PackageMaxBytes = %d, want %d", got, custom)
	}

	// 负值是非法配置，按未配置处理（而不是把上限压成负数）。
	if got := (Config{PackageMaxBytes: -1}).normalized().PackageMaxBytes; got != defaultPackageMaxBytes {
		t.Fatalf("negative normalized().PackageMaxBytes = %d, want %d", got, defaultPackageMaxBytes)
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.SessionTTL != 12*time.Hour {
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

	// 零值 Config 归一后必须与 DefaultConfig() 完全一致：默认值只有一个来源，
	// 否则 DefaultConfig 与 normalized 会各填一套，迟早分叉。
	if got, want := (Config{}).normalized(), DefaultConfig(); got != want {
		t.Fatalf("Config{}.normalized() = %+v, want %+v", got, want)
	}
	// 归一不碰下载总开关：默认仍是关闭。
	if (Config{}).normalized().AllowPackageDownload {
		t.Fatalf("normalized() 打开了 AllowPackageDownload，应保持 fail-closed")
	}
}
