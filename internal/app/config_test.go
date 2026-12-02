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

// TestSearchCacheConfigDefaults 钉住分面/总数缓存的默认值与回落（设计稿 §10.3）。
//
// 三支数值默认值都是"配错就静默退化成关闭"的类型：
//   - CacheTTL<=0 → 快照立刻过期，等于每请求回源（白付锁与哈希，还看不出坏）；
//   - CacheSize<=0 → LRU 一条都不存；
//   - CacheMaxBytes<=0 → 所有快照被判超预算。
//
// 默认值以 DefaultConfig() 为唯一来源（复核时不抄字面量，避免两处分叉时这里假绿）。
func TestSearchCacheConfigDefaults(t *testing.T) {
	defaults := DefaultConfig()
	// 默认必须**开着**：缓存是 §10 的性能手段，默认关就等于没做；
	// 反向布尔 CacheDisabled 的零值即"开"，所以零值 Config 也必须是开。
	if !defaults.CacheEnabled() {
		t.Fatalf("默认配置关闭了检索缓存：默认必须是开启")
	}
	if defaults.CacheTTL != 30*time.Second {
		t.Fatalf("CacheTTL = %v, want 30s（设计稿 §10.3）", defaults.CacheTTL)
	}
	if defaults.CacheSize != 512 {
		t.Fatalf("CacheSize = %d, want 512（设计稿 §10.3）", defaults.CacheSize)
	}
	if defaults.CacheMaxBytes != 32<<20 {
		t.Fatalf("CacheMaxBytes = %d, want 32 MiB（设计稿 §10.3）", defaults.CacheMaxBytes)
	}

	cases := []struct {
		name string
		cfg  Config
	}{
		{"零值 Config", Config{}},
		{"显式零", Config{CacheTTL: 0, CacheSize: 0, CacheMaxBytes: 0}},
		{"负值", Config{CacheTTL: -time.Second, CacheSize: -1, CacheMaxBytes: -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.cfg.normalized()
			if got.CacheTTL != defaults.CacheTTL {
				t.Fatalf("normalized().CacheTTL = %v, want %v（<=0 必须回落）", got.CacheTTL, defaults.CacheTTL)
			}
			if got.CacheSize != defaults.CacheSize {
				t.Fatalf("normalized().CacheSize = %d, want %d（<=0 必须回落）", got.CacheSize, defaults.CacheSize)
			}
			if got.CacheMaxBytes != defaults.CacheMaxBytes {
				t.Fatalf("normalized().CacheMaxBytes = %d, want %d（<=0 必须回落）",
					got.CacheMaxBytes, defaults.CacheMaxBytes)
			}
			if !got.CacheEnabled() {
				t.Fatalf("零值/负值配置把缓存关掉了：默认必须是开启")
			}
		})
	}

	// 显式正值原样生效：回落分支不能顺手覆盖合法配置。
	got := (Config{CacheTTL: 5 * time.Second, CacheSize: 7, CacheMaxBytes: 1 << 20}).normalized()
	if got.CacheTTL != 5*time.Second || got.CacheSize != 7 || got.CacheMaxBytes != 1<<20 {
		t.Fatalf("显式缓存配置被覆盖: %+v", got)
	}

	// 关闭开关不做归一：true 必须原样保留（否则"排障时临时关缓存"会静默失效）。
	if (Config{CacheDisabled: true}).normalized().CacheEnabled() {
		t.Fatalf("CacheDisabled=true 被归一成了开启")
	}
}

// TestIDSnapshotConfigDefaults 钉住代表 id 快照（设计稿 §11.1）的两支默认值与回落。
//
// 与 §10 的三支同一裁决：<=0 一律回落。IdSnapshotMaxBytes<=0 会让快照"一份都存不下"
// （snapshotQueryLimit 返回 0 → 查询无限条 → 条数 >= limit 判定成"太大"→ 永不缓存），
// IdSnapshotSize<=0 会让 LRU 一条都不存——两者都是"配错就静默退化成关闭"，
// 而 §11 的收益（340 ms → 50 ms）只在配置正确时存在。
//
// 默认值以 DefaultConfig() 为唯一来源（不抄字面量：两处分叉时这里会红）。
func TestIDSnapshotConfigDefaults(t *testing.T) {
	defaults := DefaultConfig()
	if defaults.IdSnapshotSize != 8 {
		t.Fatalf("IdSnapshotSize = %d, want 8（设计稿 §11.1）", defaults.IdSnapshotSize)
	}
	if defaults.IdSnapshotMaxBytes != 32<<20 {
		t.Fatalf("IdSnapshotMaxBytes = %d, want 32 MiB（设计稿 §11.1；实测逐版本一份 25k 组 ≈ 1.90 MiB，"+
			"8 份 ≈ 15.9 MiB 已是旧默认 16 MiB 的 99%%，没有余量）", defaults.IdSnapshotMaxBytes)
	}
	// 与 §10 的预算**相互独立**：改其中一边不得影响另一边。
	//
	// 原来的断言是"两边的数值不相等"，那只是独立性的**代理**，而 round22 把快照预算
	// 调到 32 MiB 后两者恰好同值（都 32 MiB），代理失效。这里改成真断言：
	// 显式改一边，另一边必须纹丝不动（两条 normalized 分支彼此不影响）。
	tuned := DefaultConfig()
	tuned.CacheMaxBytes = 1 << 20
	if got := tuned.normalized().IdSnapshotMaxBytes; got != defaults.IdSnapshotMaxBytes {
		t.Fatalf("改 CacheMaxBytes 影响了 IdSnapshotMaxBytes（%d → %d）：两份缓存必须独立",
			defaults.IdSnapshotMaxBytes, got)
	}
	tuned2 := DefaultConfig()
	tuned2.IdSnapshotMaxBytes = 1 << 20
	if got := tuned2.normalized().CacheMaxBytes; got != defaults.CacheMaxBytes {
		t.Fatalf("改 IdSnapshotMaxBytes 影响了 CacheMaxBytes（%d → %d）：两份缓存必须独立",
			defaults.CacheMaxBytes, got)
	}

	cases := []struct {
		name string
		cfg  Config
	}{
		{"零值 Config", Config{}},
		{"显式零", Config{IdSnapshotSize: 0, IdSnapshotMaxBytes: 0}},
		{"负值", Config{IdSnapshotSize: -1, IdSnapshotMaxBytes: -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.cfg.normalized()
			if got.IdSnapshotSize != defaults.IdSnapshotSize {
				t.Fatalf("normalized().IdSnapshotSize = %d, want %d（<=0 必须回落）",
					got.IdSnapshotSize, defaults.IdSnapshotSize)
			}
			if got.IdSnapshotMaxBytes != defaults.IdSnapshotMaxBytes {
				t.Fatalf("normalized().IdSnapshotMaxBytes = %d, want %d（<=0 必须回落）",
					got.IdSnapshotMaxBytes, defaults.IdSnapshotMaxBytes)
			}
		})
	}

	// 显式正值原样生效：回落分支不能顺手覆盖合法配置。
	got := (Config{IdSnapshotSize: 3, IdSnapshotMaxBytes: 1 << 20}).normalized()
	if got.IdSnapshotSize != 3 || got.IdSnapshotMaxBytes != 1<<20 {
		t.Fatalf("显式快照配置被覆盖: %+v", got)
	}
}

// TestSWRConfigDefaults 钉住 stale-while-revalidate（设计稿 §12）的两支配置：
//
//   - SWR **默认开启**：与缓存本身同一个取舍（反向布尔 CacheSWRDisabled），零值即开；
//   - StaleMaxFactor 默认 5，<=0 回落（0 会让"陈旧上限 = 0"，等于把 SWR 静默关掉）。
//
// 默认值以 DefaultConfig() 为唯一来源（不抄字面量：两处分叉时这里会红）。
func TestSWRConfigDefaults(t *testing.T) {
	defaults := DefaultConfig()
	if !defaults.SWREnabled() {
		t.Fatalf("默认配置关闭了 SWR：默认必须是开启（§12.1）")
	}
	if defaults.StaleMaxFactor != 5 {
		t.Fatalf("StaleMaxFactor = %d, want 5（§12.1 的默认陈旧上限倍数）", defaults.StaleMaxFactor)
	}

	cases := []struct {
		name string
		cfg  Config
	}{
		{"零值 Config", Config{}},
		{"显式零", Config{StaleMaxFactor: 0}},
		{"负值", Config{StaleMaxFactor: -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.cfg.normalized()
			if got.StaleMaxFactor != defaults.StaleMaxFactor {
				t.Fatalf("normalized().StaleMaxFactor = %d, want %d（<=0 必须回落）",
					got.StaleMaxFactor, defaults.StaleMaxFactor)
			}
			if !got.SWREnabled() {
				t.Fatalf("零值/负值配置把 SWR 关掉了：默认必须是开启")
			}
		})
	}

	// 显式正值原样生效：回落分支不能顺手覆盖合法配置。
	if got := (Config{StaleMaxFactor: 9}).normalized().StaleMaxFactor; got != 9 {
		t.Fatalf("显式 StaleMaxFactor = %d, want 9", got)
	}
	// 关闭开关不做归一：排障时临时关 SWR 必须原样生效（与 CacheDisabled 同一条裁决）。
	if (Config{CacheSWRDisabled: true}).normalized().SWREnabled() {
		t.Fatalf("CacheSWRDisabled=true 被归一成了开启")
	}
}

// TestGroupHeadConfigDefaults 钉住物化组头开关的默认方向（设计稿 §14.2）。
//
// 为什么这条一定要有：`GroupHeadDisabled` 是**反向**布尔，若哪天被写成正向
// （GroupHeadEnabled bool），零值会变成"关掉物化"——默认路径静默退回现算，
// 结果仍然正确，只是性能回到 317 ms，任何等价性用例都发现不了。
// 这里用"零值必须是启用"这一条把方向钉死。
func TestGroupHeadConfigDefaults(t *testing.T) {
	if !DefaultConfig().GroupHeadEnabled() {
		t.Fatal("DefaultConfig() 关闭了物化组头：默认必须启用（§14.2）")
	}
	if !(Config{}).normalized().GroupHeadEnabled() {
		t.Fatal("零值 Config 关闭了物化组头：反向布尔必须让零值 = 启用")
	}
	// 显式关闭必须原样生效（不做归一）：它是排障与对照测试的开关。
	if (Config{GroupHeadDisabled: true}).normalized().GroupHeadEnabled() {
		t.Fatal("GroupHeadDisabled=true 被归一成了启用")
	}
}

// TestGroupHeadRatioConfig 钉住比例阈值的默认值与回落（ADR 0008）。
//
// 为什么这条重要：这是**性能开关**，配错不会报错、只会静默把物化路径关掉
// （0 = 永不物化）或让它在目标规模上翻车。所以：默认 50%、<=0 一律回落。
//
// 从"绝对行数上限"改成"比例阈值"是因为绝对值与规模绑死（ADR 0007/0008）：
// 同一个受限比例在 5 万模型上走快路径、在 50 万模型上被永久挡住。
func TestGroupHeadRatioConfig(t *testing.T) {
	if got := DefaultConfig().GroupHeadRatio; got != DefaultGroupHeadRatio {
		t.Fatalf("默认 GroupHeadRatio = %d, want %d", got, DefaultGroupHeadRatio)
	}
	if DefaultGroupHeadRatio != 50 {
		t.Fatalf("DefaultGroupHeadRatio = %d, want 50（52%% 时快路径 436ms vs 现算 487ms，越过即翻转）",
			DefaultGroupHeadRatio)
	}
	for _, c := range []Config{{}, {GroupHeadRatio: 0}, {GroupHeadRatio: -1}} {
		if got := c.normalized().GroupHeadRatio; got != DefaultGroupHeadRatio {
			t.Fatalf("normalized().GroupHeadRatio = %d, want %d（<=0 必须回落）", got, DefaultGroupHeadRatio)
		}
	}
	if got := (Config{GroupHeadRatio: 25}).normalized().GroupHeadRatio; got != 25 {
		t.Fatalf("显式 GroupHeadRatio = %d, want 25", got)
	}
}
