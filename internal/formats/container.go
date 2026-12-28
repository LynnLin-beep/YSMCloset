package formats

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Container 是只读、有界的容器视图。条目路径一律相对包根（Root），斜杠分隔。
type Container interface {
	// Root 是包根在快照内的相对前缀（"" 表示快照根）。
	Root() string
	// Entries 返回文件条目（相对包根）。
	Entries() []Entry
	// Nested 返回被跳过的嵌套归档条目（只登记不解开）。
	Nested() []string
	// Read 有界读取单个条目。
	Read(ctx context.Context, relPath string, maxBytes int64) ([]byte, error)
	// Close 释放底层句柄。
	Close() error
}

// OpenSnapshot 打开只读容器视图，并完成全部安全校验与包根判定。
func OpenSnapshot(ctx context.Context, snap SourceSnapshot, lim Limits) (Container, error) {
	lim = lim.WithDefaults()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if snap.Path == "" {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "empty snapshot path")
	}
	switch snap.Kind {
	case "":
		// 未登记类型时按内容判定。
		return openUnknownSnapshot(ctx, snap, lim)
	case "dir":
		return openDirContainer(ctx, snap.Path, lim)
	case "zip", "ysm":
		return openFileContainer(ctx, snap.Path, lim)
	default:
		return nil, newError(ClassUnsupported, CodeUnrecognizedContainer, "unknown snapshot kind %q", snap.Kind)
	}
}

func openUnknownSnapshot(ctx context.Context, snap SourceSnapshot, lim Limits) (Container, error) {
	fi, err := os.Stat(snap.Path)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot stat snapshot")
	}
	if fi.IsDir() {
		return openDirContainer(ctx, snap.Path, lim)
	}
	return openFileContainer(ctx, snap.Path, lim)
}

// openFileContainer 按魔数决定：ZIP 容器解开，`.ysm` 魔数在 M0/M1 只索引不播放。
func openFileContainer(ctx context.Context, p string, lim Limits) (Container, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot stat snapshot")
	}
	if !fi.Mode().IsRegular() {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "snapshot is not a regular file")
	}
	if fi.Size() > lim.MaxArchiveBytes {
		return nil, newError(ClassQuota, CodeArchiveTooLarge,
			"archive is %d bytes (limit %d)", fi.Size(), lim.MaxArchiveBytes)
	}
	head, err := readHead(p, YSMHeaderLen)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot read snapshot header")
	}
	switch {
	case isZipMagic(head):
		return openZipContainer(ctx, p, lim)
	case isYSMMagic(head):
		// 设计稿 §5.2：没有经许可审核的读取接口时，.ysm 仅索引。
		// 受保护容器另有硬约束：不尝试解密、不猜内容（只换更准确的说明文字）。
		if h, ok := ProbeYSMHeader(head); ok && h.Protected {
			return nil, newError(ClassUnsupported, CodeYSMDecodeUnsupported,
				"protected ysm container is index-only; decryption is not attempted")
		}
		return nil, newError(ClassUnsupported, CodeYSMDecodeUnsupported,
			"ysm container decode is index-only in this milestone")
	default:
		return nil, newError(ClassCorrupt, CodeUnrecognizedContainer, "container signature is not recognised")
	}
}

// detectRoot 选出唯一包根。选最浅的候选；同一层出现多个候选即 AMBIGUOUS_ROOT。
func detectRoot(relPaths []string) (string, error) {
	candidates := make(map[string]struct{})
	for _, rel := range relPaths {
		base := path.Base(rel)
		if isManifestFile(base) || isGeometryFile(base) {
			dir := path.Dir(rel)
			if dir == "." {
				dir = ""
			}
			candidates[dir] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return "", newError(ClassUnsupported, CodeNoModelRoot, "no manifest.json or geometry.*.json found")
	}
	minDepth := -1
	for dir := range candidates {
		d := 0
		if dir != "" {
			d = strings.Count(dir, "/") + 1
		}
		if minDepth < 0 || d < minDepth {
			minDepth = d
		}
	}
	var shallowest []string
	for dir := range candidates {
		d := 0
		if dir != "" {
			d = strings.Count(dir, "/") + 1
		}
		if d == minDepth {
			shallowest = append(shallowest, dir)
		}
	}
	if len(shallowest) > 1 {
		return "", newError(ClassUnsupported, CodeAmbiguousRoot,
			"archive has %d candidate model roots; refusing to guess", len(shallowest))
	}
	return shallowest[0], nil
}

// stripRoot 去掉包根前缀。
func stripRoot(root, rel string) string {
	if root == "" {
		return rel
	}
	return strings.TrimPrefix(rel, root+"/")
}

// container 同时承载目录与 ZIP 两种来源。
type container struct {
	root    string
	entries []Entry
	nested  []string
	files   map[string]fileRef
	base    string // 目录快照的绝对根
	rc      *zip.ReadCloser
}

type fileRef struct {
	abs  string
	zipf *zip.File
	size int64
}

func (c *container) Root() string     { return c.root }
func (c *container) Entries() []Entry { return c.entries }
func (c *container) Nested() []string { return c.nested }

func (c *container) Close() error {
	if c.rc != nil {
		return c.rc.Close()
	}
	return nil
}

// Read 有界读取；路径再校验一次，未知条目与越界一律拒绝。
func (c *container) Read(ctx context.Context, relPath string, maxBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rel, err := safeRelPath(relPath)
	if err != nil {
		return nil, err
	}
	ref, ok := c.files[rel]
	if !ok {
		return nil, newError(ClassCorrupt, CodeUnknownEntry, "entry %q was not listed", rel)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultLimits().MaxEntryBytes
	}
	if ref.size > maxBytes {
		return nil, newError(ClassQuota, CodeEntryTooLarge, "entry %q is %d bytes (limit %d)", rel, ref.size, maxBytes)
	}
	if ref.zipf != nil {
		rc, err := ref.zipf.Open()
		if err != nil {
			return nil, newError(ClassCorrupt, CodeZipCorrupt, "cannot open zip entry %q", rel)
		}
		defer rc.Close()
		return readBounded(rc, maxBytes, rel)
	}
	// 目录来源：拒绝符号链接，且必须仍在快照根内。
	abs := c.resolve(ref.abs)
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnknownEntry, "entry %q disappeared", rel)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, newError(ClassCorrupt, CodeSymlinkRejected, "entry %q is a symlink", rel)
	}
	if !fi.Mode().IsRegular() {
		return nil, newError(ClassCorrupt, CodeUnknownEntry, "entry %q is not a regular file", rel)
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnknownEntry, "cannot open entry %q", rel)
	}
	defer f.Close()
	return readBounded(f, maxBytes, rel)
}

// resolve 确保目录来源的绝对路径没有逃出快照根。
func (c *container) resolve(abs string) string {
	if c.base == "" {
		return abs
	}
	rel, err := filepath.Rel(c.base, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.Join(c.base, filepath.Base(abs))
	}
	return abs
}

func readBounded(r io.Reader, maxBytes int64, rel string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, newError(ClassCorrupt, CodeZipCorrupt, "cannot read entry %q", rel)
	}
	if int64(len(data)) > maxBytes {
		return nil, newError(ClassQuota, CodeEntryTooLarge, "entry %q exceeds limit %d", rel, maxBytes)
	}
	return data, nil
}

// openDirContainer 以受信目录为锚遍历：拒绝符号链接、穿越、深度/项数超限与大小写冲突。
func openDirContainer(ctx context.Context, dir string, lim Limits) (Container, error) {
	base, err := filepath.Abs(dir)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot resolve snapshot path")
	}
	fi, err := os.Lstat(base)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot stat snapshot directory")
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return nil, newError(ClassCorrupt, CodeSymlinkRejected, "snapshot root is a symlink")
	}
	if !fi.IsDir() {
		return nil, newError(ClassCorrupt, CodeNotDirectory, "snapshot is not a directory")
	}

	c := &container{base: base, files: map[string]fileRef{}}
	var rels []string
	count := 0
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot walk snapshot directory")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == base {
			return nil
		}
		rel, relErr := filepath.Rel(base, p)
		if relErr != nil {
			return newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot compute relative path")
		}
		rel = filepath.ToSlash(rel)
		if _, err := safeRelPath(rel); err != nil {
			return err
		}
		if depthExceeded(rel, lim.MaxDepth) {
			return newError(ClassQuota, CodeDepthLimit, "path depth exceeds limit %d", lim.MaxDepth)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return newError(ClassCorrupt, CodeSymlinkRejected, "symlink entries are rejected")
		}
		count++
		if count > lim.MaxZipEntries {
			return newError(ClassQuota, CodeZipEntryLimit, "directory has more than %d entries", lim.MaxZipEntries)
		}
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return newError(ClassCorrupt, CodeUnreadableSnapshot, "cannot stat entry")
		}
		if !info.Mode().IsRegular() {
			return newError(ClassCorrupt, CodeSymlinkRejected, "non-regular entries are rejected")
		}
		if isNestedArchive(rel) {
			c.nested = append(c.nested, rel)
			return nil
		}
		rels = append(rels, rel)
		c.files[rel] = fileRef{abs: p, size: info.Size()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := checkCaseCollision(rels); err != nil {
		return nil, err
	}
	root, err := detectRoot(rels)
	if err != nil {
		return nil, err
	}
	c.root = root
	for _, rel := range rels {
		if root != "" && !strings.HasPrefix(rel, root+"/") {
			continue
		}
		inner := stripRoot(root, rel)
		c.entries = append(c.entries, Entry{RelPath: inner, SizeBytes: c.files[rel].size})
	}
	c.files = reindex(c.files, root)
	return c, nil
}

// reindex 把 files map 的键重建为相对包根的路径。
func reindex(files map[string]fileRef, root string) map[string]fileRef {
	if root == "" {
		return files
	}
	out := make(map[string]fileRef, len(files))
	for rel, ref := range files {
		if strings.HasPrefix(rel, root+"/") {
			out[strings.TrimPrefix(rel, root+"/")] = ref
		}
	}
	return out
}

// openZipContainer 打开 ZIP 并逐条校验；限制项数与解压量（不可信输入，设计稿 §5.3）。
func openZipContainer(ctx context.Context, p string, lim Limits) (Container, error) {
	rc, err := zip.OpenReader(p)
	if err != nil {
		return nil, newError(ClassCorrupt, CodeZipCorrupt, "cannot open zip container")
	}
	c := &container{rc: rc, files: map[string]fileRef{}}
	if len(rc.File) > lim.MaxZipEntries {
		rc.Close()
		return nil, newError(ClassQuota, CodeZipEntryLimit,
			"archive has %d entries (limit %d)", len(rc.File), lim.MaxZipEntries)
	}

	var (
		rels  []string
		total uint64
	)
	for _, zf := range rc.File {
		if err := ctx.Err(); err != nil {
			rc.Close()
			return nil, err
		}
		raw := zf.Name
		if strings.HasSuffix(raw, "/") {
			continue // 目录条目
		}
		rel, err := safeRelPath(raw)
		if err != nil {
			rc.Close()
			return nil, err
		}
		if depthExceeded(rel, lim.MaxDepth) {
			rc.Close()
			return nil, newError(ClassQuota, CodeDepthLimit, "entry depth exceeds limit %d", lim.MaxDepth)
		}
		if zf.Mode()&fs.ModeSymlink != 0 {
			rc.Close()
			return nil, newError(ClassCorrupt, CodeSymlinkRejected, "zip symlink entries are rejected")
		}
		if zf.UncompressedSize64 > uint64(lim.MaxEntryBytes) {
			rc.Close()
			return nil, newError(ClassQuota, CodeZipEntryBytes,
				"entry is %d bytes (limit %d)", zf.UncompressedSize64, lim.MaxEntryBytes)
		}
		total += zf.UncompressedSize64
		if total > uint64(lim.MaxExtractBytes) {
			rc.Close()
			return nil, newError(ClassQuota, CodeZipExtractLimit,
				"archive expands beyond limit %d", lim.MaxExtractBytes)
		}
		if isNestedArchive(rel) {
			c.nested = append(c.nested, rel)
			continue
		}
		rels = append(rels, rel)
		c.files[rel] = fileRef{zipf: zf, size: int64(zf.UncompressedSize64)}
	}
	if err := checkCaseCollision(rels); err != nil {
		rc.Close()
		return nil, err
	}
	root, err := detectRoot(rels)
	if err != nil {
		rc.Close()
		return nil, err
	}
	c.root = root
	for _, rel := range rels {
		if root != "" && !strings.HasPrefix(rel, root+"/") {
			continue
		}
		c.entries = append(c.entries, Entry{RelPath: stripRoot(root, rel), SizeBytes: c.files[rel].size})
	}
	c.files = reindex(c.files, root)
	return c, nil
}

// readHead 读取文件开头最多 n 字节。
func readHead(p string, n int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	m, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:m], nil
}

// isZipMagic 报告是否 ZIP 本地文件头/空归档/分卷结束签名。
func isZipMagic(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	switch {
	case b[0] == 'P' && b[1] == 'K' && b[2] == 0x03 && b[3] == 0x04:
		return true
	case b[0] == 'P' && b[1] == 'K' && b[2] == 0x05 && b[3] == 0x06:
		return true
	case b[0] == 'P' && b[1] == 'K' && b[2] == 0x07 && b[3] == 0x08:
		return true
	}
	return false
}

// isYSMMagic 报告头部是否是 `.ysm` 容器：`YSM` + 版本字节 + 可选标记区（见 ysm.go）。
//
// 版本字节本身不参与判定：0、字母、上游新数字都仍是 `.ysm` 家族，
// 只是版本未知（version_unknown），不当损坏。
func isYSMMagic(b []byte) bool {
	_, ok := ysmMagicOffset(b)
	return ok
}

// versionBucket 把版本号映射到设计稿 §5.2 的分桶（常量见 ysm_consts.go）。
func versionBucket(version string) string {
	major, ok := majorVersion(version)
	if !ok {
		return VersionBucketUnknown
	}
	switch {
	case major < 4:
		return VersionBucketLT4
	case major <= 15:
		return VersionBucket4To15
	case major <= 25:
		return VersionBucket16To25
	case major <= 31:
		return VersionBucket26To31
	default:
		return VersionBucketGE32
	}
}

// majorVersion 解析版本号的主版本；无法解析返回 ok=false。
func majorVersion(version string) (int, bool) {
	s := strings.TrimSpace(version)
	if s == "" {
		return 0, false
	}
	var major int
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			major = major*10 + int(c-'0')
			digits++
			continue
		}
		if c == '.' || c == '-' || c == '+' {
			break
		}
		return 0, false
	}
	if digits == 0 {
		return 0, false
	}
	return major, true
}
