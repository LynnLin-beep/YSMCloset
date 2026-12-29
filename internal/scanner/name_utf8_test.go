package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestScanSkipsNamesThatAreNotUTF8 钉住"一个 GBK 文件名不该毁掉整根扫描"。
//
// 事故（已复现）：目录里有一个 GBK 编码的文件名（`初音` 在 GBK 下是 0xb3 0xf5 0xd2 0xf4，
// 在 UTF-8 下非法）时，扫描会把 rel_path 原样写进 utf8mb4 列，MariaDB 直接报
// `Error 1366 Incorrect string value`，**整笔扫描事务回滚**——该根目录下连合法文件
// 都一条都进不了库，用户看到的是驱动层的字节转义报错。
//
// 正确行为：逐条跳过（存储层根本表示不了这个名字），点名到具体文件（字节转义，
// 便于运维按名字找到并改名），其余文件照常入库；遍历本身是完整的，所以**不**降级
// `complete`（否则该根永远不会把已删来源标成 missing）。
func TestScanSkipsNamesThatAreNotUTF8(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "正常_1.0.ysm"), "YSM3")

	gbk := string([]byte{0xb3, 0xf5, 0xd2, 0xf4}) + "_1.0.ysm"
	if err := os.WriteFile(filepath.Join(root, gbk), []byte("YSM3"), 0o644); err != nil {
		t.Fatalf("write gbk name: %v", err)
	}

	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("一个非法名字不该让整根对账失败: %v", err)
	}

	sources := store.sourcesOf(testRootID)
	if len(sources) != 1 || sources[0].RelPath != "正常_1.0.ysm" {
		var got []string
		for _, s := range sources {
			got = append(got, s.RelPath)
		}
		t.Fatalf("合法文件必须照常入库、非法名字必须被跳过：got %v", got)
	}

	if !hasDiag(rep.Diagnostics, DiagNameNotUTF8) {
		t.Fatalf("缺少 %s 诊断（运维需要知道是哪个文件）：%+v", DiagNameNotUTF8, rep.Diagnostics)
	}
	// 诊断必须能让人找到那个文件：字节转义（\\xb3 形式），而不是替换成 U+FFFD
	// （后者对多个不同 GBK 名字会长得一模一样，等于没告诉是哪个）。
	if !diagMentionsEscapedBytes(rep.Diagnostics, "xb3") {
		t.Fatalf("诊断信息缺少字节转义的文件名：%+v", rep.Diagnostics)
	}
	if rep.Errors == 0 {
		t.Fatal("跳过一个名字应当计入 errors（否则运维以为这轮什么都没发生）")
	}
	// 遍历是完整的：我们看到了这个目录里的每一条，只是有一条表示不了。
	if !rep.Complete {
		t.Fatal("complete 降级会让该根永远不再把已删来源标 missing；这个场景不该降级")
	}
}

// TestScanSkipsSubtreesUnderNonUTF8Directory 覆盖更常见的真实形状：
// **目录名**是 GBK（下载来的模型包目录），里面的文件本身都是合法的。
//
// 整个子树都不该入库（它的 rel_path 前缀表示不了），但也不能让扫描失败；
// 旁边合法的包照常登记。
func TestScanSkipsSubtreesUnderNonUTF8Directory(t *testing.T) {
	root := t.TempDir()
	// 合法的包目录。
	mustWrite(t, filepath.Join(root, "good", "manifest.json"), `{"format_version":"1.0"}`)
	mustWrite(t, filepath.Join(root, "good", "geometry.json"), `{"format_version":"1.12.0","minecraft:geometry":[]}`)

	// GBK 目录名，里面是完整的合法包。
	gbkDir := string([]byte{0xb3, 0xf5, 0xd2, 0xf4})
	bad := filepath.Join(root, gbkDir)
	mustWrite(t, filepath.Join(bad, "manifest.json"), `{"format_version":"1.0"}`)
	mustWrite(t, filepath.Join(bad, "geometry.json"), `{"format_version":"1.12.0","minecraft:geometry":[]}`)

	store := newStubStore()
	store.addRoot(testRootID, root, true)
	sc := newScanner(t, store, nil)

	rep, err := sc.Reconcile(context.Background(), testRootID, ModeFull)
	if err != nil {
		t.Fatalf("GBK 目录名不该让整根对账失败: %v", err)
	}
	sources := store.sourcesOf(testRootID)
	if len(sources) != 1 || sources[0].RelPath != "good" {
		var got []string
		for _, s := range sources {
			got = append(got, s.RelPath)
		}
		t.Fatalf("只应登记合法目录：got %v", got)
	}
	if !hasDiag(rep.Diagnostics, DiagNameNotUTF8) {
		t.Fatalf("缺少 %s 诊断：%+v", DiagNameNotUTF8, rep.Diagnostics)
	}
}

func diagMentionsEscapedBytes(diags []domain.Diagnostic, needle string) bool {
	for _, d := range diags {
		// strconv.Quote 会把 0xb3 渲染成 `\xb3`；这里同时接受大小写两种写法。
		if strings.Contains(strings.ToLower(d.Message), strings.ToLower(needle)) ||
			strings.Contains(strings.ToLower(d.ScopeID), strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

// TestValidNameRejectsInvalidUTF8 是最小单元：名字校验本身必须拒绝非法 UTF-8。
func TestValidNameRejectsInvalidUTF8(t *testing.T) {
	if validName(string([]byte{0xb3, 0xf5})) {
		t.Fatal("非法 UTF-8 名字必须被拒绝（存储层 utf8mb4 表示不了它）")
	}
	if !validName("正常.ysm") {
		t.Fatal("合法 UTF-8 名字不该被拒绝")
	}
	// 合法但不常见的字符（emoji、组合字符）必须放过：它们能存进 utf8mb4。
	if !validName("模型🎨.ysm") {
		t.Fatal("四字节 UTF-8 字符必须允许")
	}
}

// 让 strconv 的引用在测试文件里可见（诊断格式由实现决定，这里只是断言"能被找到"）。
var _ = strconv.Quote

// TestRenameTargetAllowedDecision 逐条钉住"改名落点"的判定。
//
// 为什么要抽成纯函数来测：其中一条（"目标存在，但它就是源自己"）只在**大小写不敏感**的
// 文件系统上出现——Windows 上把 `AA_BB` 规范化成 `aa_bb` 时，`Stat("aa_bb")` 命中的正是
// 源文件本身。旧实现一律报 TARGET_EXISTS，于是这个文件永远无法被规范化，而用户在目录里
// 找不到任何冲突文件。Linux（大小写敏感）复现不了这个形状，只能测判定本身。
func TestRenameTargetAllowedDecision(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "AA_BB.ysm")
	if err := os.WriteFile(srcPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	srcInfo, err := os.Lstat(srcPath)
	if err != nil {
		t.Fatalf("lstat src: %v", err)
	}

	// 1) 目标不存在 → 允许。
	allow, reason := renameTargetAllowed(srcInfo, nil, os.ErrNotExist)
	if !allow || reason != nil {
		t.Fatalf("目标不存在应允许改名，got allow=%v reason=%v", allow, reason)
	}

	// 2) 目标存在且**是同一份文件**（用硬链接构造：同 inode）→ 允许。
	linkPath := filepath.Join(dir, "aa_bb.ysm")
	if err := os.Link(srcPath, linkPath); err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	linkInfo, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("lstat link: %v", err)
	}
	allow, reason = renameTargetAllowed(srcInfo, linkInfo, nil)
	if !allow || reason != nil {
		t.Fatalf("目标就是源自己时应允许（仅大小写改名），got allow=%v reason=%v", allow, reason)
	}

	// 3) 目标存在且是**另一份文件** → 拒绝，且原因是 TARGET_EXISTS。
	otherPath := filepath.Join(dir, "other.ysm")
	if err := os.WriteFile(otherPath, []byte("y"), 0o600); err != nil {
		t.Fatalf("write other: %v", err)
	}
	otherInfo, err := os.Lstat(otherPath)
	if err != nil {
		t.Fatalf("lstat other: %v", err)
	}
	allow, reason = renameTargetAllowed(srcInfo, otherInfo, nil)
	if allow || reason == nil {
		t.Fatalf("目标存在且是别的文件必须拒绝，got allow=%v", allow)
	}
	var syncErr *fileNameSyncError
	if !errors.As(reason, &syncErr) || syncErr.reason != domain.FilenameSyncTargetExists {
		t.Fatalf("拒绝原因 = %v，want TARGET_EXISTS", reason)
	}

	// 4) 检查目标时出错（权限等）→ 拒绝，原因是 WRITE_DENIED。
	allow, reason = renameTargetAllowed(srcInfo, nil, os.ErrPermission)
	if allow {
		t.Fatal("无法检查目标时不该放行")
	}
	if !errors.As(reason, &syncErr) || syncErr.reason != domain.FilenameSyncWriteDenied {
		t.Fatalf("拒绝原因 = %v，want WRITE_DENIED", reason)
	}
}
