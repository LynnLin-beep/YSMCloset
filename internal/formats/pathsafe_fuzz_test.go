package formats

import (
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzSafeRelPath 把容器内的条目路径当成**敌意输入**（zip 头里的 name 完全由打包者决定）。
//
// 唯一必须成立的性质：**接受即安全**。只要 safeRelPath 返回 nil 错误，规范化结果就不能
// 以任何方式逃出根目录——不含 `..` 段、不是绝对路径、不含 NUL/反斜杠，且与根拼接后再
// 求相对路径不会以 ".." 开头。zip-slip 的所有变体都应当在这里被拦住。
func FuzzSafeRelPath(f *testing.F) {
	for _, seed := range []string{
		"a.png", "dir/a.png", "./a.png", "a//b.png", "..", "../a", "a/../../b",
		"/etc/passwd", `\\server\share\x`, `C:\x`, "c:/x", "a\x00b", "", ".", "./",
		"dir/./a.png", "a/../b.png", "a\\b", "//", "///x", "a/b/../../c",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, err := safeRelPath(in)
		if err != nil {
			return
		}
		if out == "" || out == "." {
			t.Fatalf("接受了一个空路径：%q → %q", in, out)
		}
		if strings.ContainsRune(out, 0) || strings.Contains(out, `\`) {
			t.Fatalf("接受结果含 NUL 或反斜杠：%q → %q", in, out)
		}
		if path.IsAbs(out) || filepath.IsAbs(out) {
			t.Fatalf("接受了一个绝对路径：%q → %q", in, out)
		}
		if path.Clean(out) != out {
			t.Fatalf("接受结果不是规范形式：%q → %q（Clean 后 %q）", in, out, path.Clean(out))
		}
		for _, seg := range strings.Split(out, "/") {
			if seg == ".." || seg == "." {
				t.Fatalf("接受结果含穿越段：%q → %q", in, out)
			}
		}
		// 与根拼接后不能逃出根（这是 zip-slip 的定义）。
		const root = "/srv/library/pkg"
		joined := filepath.Join(root, filepath.FromSlash(out))
		rel, relErr := filepath.Rel(root, joined)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("接受结果逃出了根：%q → %q（拼接 %q，相对 %q）", in, out, joined, rel)
		}
	})
}
