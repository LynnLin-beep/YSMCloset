package formats

import (
	"path"
	"strings"
)

// safeRelPath 校验并规范化容器相对路径。
//
// 拒绝（设计稿 §5.3、worker 协议不变量 2）：
//   - 空路径、"."、".." 与任何 `..` 段（目录穿越）
//   - 绝对路径（POSIX /）、Windows 盘符（`C:`）、UNC（`\\server\share`、`\\?\`）
//   - NUL 字节
//
// 接受并规范化：反斜杠转正斜杠、折叠重复分隔符、去掉 "./" 前缀。
// 返回值一律为斜杠分隔、无前导分隔符的相对路径。
func safeRelPath(p string) (string, error) {
	if p == "" {
		return "", newError(ClassCorrupt, CodeUnsafePath, "empty path")
	}
	if strings.ContainsRune(p, 0) {
		return "", newError(ClassCorrupt, CodeUnsafePath, "path contains NUL byte")
	}
	// 反斜杠先统一，才能识别 `\\server\share` 这类 UNC。
	q := strings.ReplaceAll(p, "\\", "/")

	if strings.HasPrefix(q, "//") {
		return "", newError(ClassCorrupt, CodeUnsafePath, "UNC or extended path prefix rejected")
	}
	if strings.HasPrefix(q, "/") {
		return "", newError(ClassCorrupt, CodeUnsafePath, "absolute path rejected")
	}
	if len(q) >= 2 && isASCIILetter(q[0]) && q[1] == ':' {
		return "", newError(ClassCorrupt, CodeUnsafePath, "drive-qualified path rejected")
	}

	clean := path.Clean(q)
	switch {
	case clean == ".", clean == "/", clean == "":
		return "", newError(ClassCorrupt, CodeUnsafePath, "empty path after normalization")
	case clean == ".." || strings.HasPrefix(clean, "../"):
		return "", newError(ClassCorrupt, CodeUnsafePath, "parent traversal rejected")
	case strings.HasPrefix(clean, "/"):
		return "", newError(ClassCorrupt, CodeUnsafePath, "absolute path rejected")
	}
	return clean, nil
}

// checkCaseCollision 拒绝仅在大小写上有差异的路径（Windows 上是同一个文件）。
//
// 逐段比较：`dir/a.png` 与 `DIR/b.png` 会落到同一个 Windows 目录，同样视为冲突。
func checkCaseCollision(relPaths []string) error {
	files := make(map[string]string, len(relPaths))
	dirs := make(map[string]string)
	for _, p := range relPaths {
		key := strings.ToLower(p)
		if prev, ok := files[key]; ok && prev != p {
			return newError(ClassCorrupt, CodePathCaseCollision, "paths differ only by case")
		}
		files[key] = p

		parts := strings.Split(p, "/")
		for i := 1; i < len(parts); i++ {
			orig := strings.Join(parts[:i], "/")
			key := strings.ToLower(orig)
			if prev, ok := dirs[key]; ok && prev != orig {
				return newError(ClassCorrupt, CodePathCaseCollision, "directories differ only by case")
			}
			dirs[key] = orig
		}
	}
	return nil
}

// depthExceeded 报告相对路径是否超过深度上限（以分隔符个数计）。
func depthExceeded(rel string, maxDepth int) bool {
	if maxDepth <= 0 {
		return false
	}
	return strings.Count(rel, "/") > maxDepth
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// isNestedArchive 报告条目是否是嵌套归档（只登记不解开）。
func isNestedArchive(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".zip", ".ysm", ".jar", ".7z", ".rar", ".gz", ".tgz", ".bz2", ".xz", ".tar":
		return true
	}
	return false
}

// isGeometryFile 报告文件名是否是几何定义：`geometry.json` 或 `geometry.<name>.json`。
func isGeometryFile(base string) bool {
	if !strings.HasSuffix(strings.ToLower(base), ".json") {
		return false
	}
	lower := strings.ToLower(base)
	return lower == "geometry.json" || strings.HasPrefix(lower, "geometry.")
}

// isAnimationFile 报告文件名是否是动画定义：`animation.json`、`animations.json`、
// `*.animation.json` 或 `animations/` 目录下的 json。
func isAnimationFile(rel string) bool {
	lower := strings.ToLower(rel)
	if !strings.HasSuffix(lower, ".json") {
		return false
	}
	base := path.Base(lower)
	switch {
	case base == "animation.json", base == "animations.json":
		return true
	case strings.HasSuffix(base, ".animation.json"):
		return true
	case strings.HasPrefix(lower, "animations/"), strings.HasPrefix(lower, "animation/"):
		return true
	}
	return false
}

// isManifestFile 报告文件名是否是现代清单。
func isManifestFile(base string) bool {
	return strings.EqualFold(base, "manifest.json")
}

// isRouletteFile 报告文件名是否是旧版轮盘定义（extra_animation.json）。
func isRouletteFile(base string) bool {
	return strings.EqualFold(base, "extra_animation.json")
}

// isTextureFile 报告文件名是否是首版支持的纹理类型。
func isTextureFile(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png", ".jpg", ".jpeg":
		return true
	}
	return false
}

// mediaTypeOf 返回首版支持的纹理 MIME（白名单：image/png、image/jpeg）。
func mediaTypeOf(rel string) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	}
	return ""
}

// isForeignImageFile 报告是否是白名单外的图片类型（需诊断，不当作错误）。
func isForeignImageFile(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".webp", ".avif", ".gif", ".bmp", ".tga", ".tif", ".tiff":
		return true
	}
	return false
}
