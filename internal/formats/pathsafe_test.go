package formats

import (
	"strings"
	"testing"
)

// safeRelPath 是容器条目与 worker 输出路径的统一出口：所有不安全形态都必须被拒。
func TestSafeRelPathRejectsUnsafeForms(t *testing.T) {
	bad := map[string]string{
		"empty":            "",
		"dot":              ".",
		"dotdot":           "..",
		"parent escape":    "../evil",
		"nested escape":    "a/../../etc/passwd",
		"trailing parent":  "a/..",
		"absolute posix":   "/etc/passwd",
		"absolute windows": `C:\Windows\win.ini`,
		"drive relative":   "C:evil",
		"unc":              `\\server\share\evil`,
		"extended unc":     `\\?\C:\evil`,
		"nul byte":         "a/\x00b.png",
		"only slashes":     "///",
	}
	for name, p := range bad {
		if name == "nul byte" {
			// NUL 在不同平台上表现不同，但必须被拒。
			if _, err := safeRelPath(p); err == nil {
				t.Fatalf("%s: safeRelPath(%q) = nil error, want rejection", name, p)
			}
			continue
		}
		if _, err := safeRelPath(p); err == nil {
			t.Fatalf("%s: safeRelPath(%q) = nil error, want rejection", name, p)
		}
	}
}

func TestSafeRelPathAcceptsAndNormalizes(t *testing.T) {
	cases := map[string]string{
		"res/tex_body.png":  "res/tex_body.png",
		"./res/a.png":       "res/a.png",
		`res\a.png`:         "res/a.png",
		"a//b.png":          "a/b.png",
		"geometry.json":     "geometry.json",
		"models/main.json":  "models/main.json",
		"deep/a/b/c/d/e.js": "deep/a/b/c/d/e.js",
	}
	for in, want := range cases {
		got, err := safeRelPath(in)
		if err != nil {
			t.Fatalf("safeRelPath(%q) error = %v, want nil", in, err)
		}
		if got != want {
			t.Fatalf("safeRelPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// 大小写规范化冲突必须被拒（Windows 上同名，Linux 上是两个文件）。
func TestCheckCaseCollisions(t *testing.T) {
	if err := checkCaseCollision([]string{"A.png", "a.png"}); err == nil {
		t.Fatal("checkCaseCollision(A.png, a.png) = nil, want collision error")
	}
	if err := checkCaseCollision([]string{"a.png", "b.png"}); err != nil {
		t.Fatalf("checkCaseCollision distinct names = %v, want nil", err)
	}
	if err := checkCaseCollision([]string{"dir/a.png", "DIR/b.png"}); err == nil {
		t.Fatal("directory-case collision not detected")
	}
}

func TestVersionBucket(t *testing.T) {
	cases := map[string]string{
		"1.2":   "<4",
		"3":     "<4",
		"4":     "4-15",
		"15.9":  "4-15",
		"16":    "16-25",
		"25.1":  "16-25",
		"26":    "26-31",
		"31.0":  "26-31",
		"32":    ">=32",
		"100.4": ">=32",
		"":      VersionBucketUnknown,
		"abc":   VersionBucketUnknown,
	}
	for in, want := range cases {
		if got := versionBucket(in); got != want {
			t.Fatalf("versionBucket(%q) = %q, want %q", in, got, want)
		}
	}
}

// 错误必须带稳定分类与错误码，供 httpapi/作业队列映射。
func TestCodeErrorClassification(t *testing.T) {
	err := &CodeError{Class: ClassQuota, Code: CodeZipEntryLimit, Message: "too many"}
	if err.Error() == "" || !strings.Contains(err.Error(), CodeZipEntryLimit) {
		t.Fatalf("CodeError.Error() = %q, want it to contain %q", err.Error(), CodeZipEntryLimit)
	}
	if !IsQuota(err) {
		t.Fatal("IsQuota(quota error) = false, want true")
	}
	if !err.Is(ErrQuota) {
		t.Fatal("errors.Is(err, ErrQuota) = false, want true")
	}
}
