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

// TestSessionTTLAndBulkTagLimitFallBack 钉住另外两支"配错就整体坏掉"的默认值。
//
// 为什么必须补：原来只有 PackageMaxBytes 的负值分支被测试守着。SessionTTL<=0 会让会话
// 一登录就过期（所有请求 401），BulkTagLimit<=0 会让所有批量操作直接被判超限——两者都是
// "零值不安全"的字段，normalized() 里各有一支回落，却没人守着。默认值以 DefaultConfig()
// 为唯一来源，避免测试里再抄一份字面量（两处默认值分叉时这里会红）。
func TestSessionTTLAndBulkTagLimitFallBack(t *testing.T) {
	defaults := DefaultConfig()
	cases := []struct {
		name string
		cfg  Config
	}{
		{"零值 Config", Config{}},
		{"显式零", Config{SessionTTL: 0, BulkTagLimit: 0}},
		{"负值", Config{SessionTTL: -time.Second, BulkTagLimit: -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.cfg.normalized()
			if got.SessionTTL != defaults.SessionTTL {
				t.Fatalf("normalized().SessionTTL = %v, want %v（<=0 必须回落到默认值）",
					got.SessionTTL, defaults.SessionTTL)
			}
			if got.BulkTagLimit != defaults.BulkTagLimit {
				t.Fatalf("normalized().BulkTagLimit = %d, want %d（<=0 必须回落到默认值）",
					got.BulkTagLimit, defaults.BulkTagLimit)
			}
		})
	}

	// 显式正值必须原样生效：回落分支不能顺手把合法配置也覆盖掉。
	got := (Config{SessionTTL: 30 * time.Minute, BulkTagLimit: 7}).normalized()
	if got.SessionTTL != 30*time.Minute {
		t.Fatalf("显式 SessionTTL = %v, want 30m", got.SessionTTL)
	}
	if got.BulkTagLimit != 7 {
		t.Fatalf("显式 BulkTagLimit = %d, want 7", got.BulkTagLimit)
	}
}
