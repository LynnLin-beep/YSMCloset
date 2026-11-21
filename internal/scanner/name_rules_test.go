package scanner

// 名字规则的**扫描器一侧**表（fix round 3 / m3 的 parity 用例的两半之一）。
//
// internal/app/download.go 的 validPackageName 比这里更严格（多拒绝 Windows 解压侧的
// 非法形态）。两个包各自锁自己的一半：
//   - 这里锁定"扫描器拒绝哪些名字"；
//   - internal/app/download_test.go 的 TestPackageNameParity 锁定"下载拒绝集 ⊇ 扫描器拒绝集"。
//
// 没有自动 parity 机制（两份实现是有意的：那个包是"发现"，这里是"分发"），
// 因此任一侧放宽规则时，至少要有一个测试失败来提醒。

import "testing"

// TestValidNameRejectsUnsafeNames 锁定扫描器的拒绝集（与 app 侧 parity 表同源）。
func TestValidNameRejectsUnsafeNames(t *testing.T) {
	rejects := []string{
		"", ".", "..", "a/b", `a\b`, "/abs", "C:evil", "//server/share",
		"a\x00b", "a\x1fb", "a\x7fb",
	}
	for _, name := range rejects {
		if validName(name) {
			t.Fatalf("validName(%q) = true, want false", name)
		}
	}
	accepts := []string{
		"pkg", "模型_1.0", "a b", "a-b_c.d", "console.txt", "com10", "lpt0",
		// 下面这些是扫描器**接受**、下载侧因为 Windows 非法形态而拒绝的：
		// 差异方向必须是这一侧（下载更严），见 app 的 TestPackageNameParity。
		"ab:c", "a*b", "a?b", `a"b`, "a<b", "a>b", "a|b", "CON", "NUL.txt", "COM1", "LPT9", "trailing.", "trailing ",
	}
	for _, name := range accepts {
		if !validName(name) {
			t.Fatalf("validName(%q) = false, want true（扫描器这一侧的口径）", name)
		}
	}
}

// TestValidRelPathRejectsTraversal 锁定扫描器对整条相对路径的拒绝集。
func TestValidRelPathRejectsTraversal(t *testing.T) {
	rejects := []string{"", ".", "../x", "a/../b", "/abs", "a/b/", `a\b`, "C:/x", "a\x00b", "a//b"}
	for _, rel := range rejects {
		if validRelPath(rel) {
			t.Fatalf("validRelPath(%q) = true, want false", rel)
		}
	}
	accepts := []string{"pkg", "a/b/c.zip", "模型_1.0/textures"}
	for _, rel := range accepts {
		if !validRelPath(rel) {
			t.Fatalf("validRelPath(%q) = false, want true", rel)
		}
	}
}
