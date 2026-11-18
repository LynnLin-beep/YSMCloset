package formats

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// snapshotSource 用受信快照路径实现 BoundedSource：只按相对路径读取，永远不暴露目录列举之外的入口。
type snapshotSource struct {
	snap SourceSnapshot
	lim  Limits
}

// NewDirSource 把目录快照包装成有界探测源。
func NewDirSource(dir string) BoundedSource {
	return &snapshotSource{
		snap: SourceSnapshot{Path: dir, Kind: domain.FileDir},
		lim:  DefaultLimits(),
	}
}

// NewFileSource 把文件快照包装成有界探测源；容器类型由内容判定，扩展名只作线索。
func NewFileSource(p string) BoundedSource {
	kind := domain.FileZip
	if strings.EqualFold(filepath.Ext(p), ".ysm") {
		kind = domain.FileYSM
	}
	return &snapshotSource{snap: SourceSnapshot{Path: p, Kind: kind}, lim: DefaultLimits()}
}

// NewSnapshotSource 把已登记的来源快照包装成有界探测源。
func NewSnapshotSource(snap SourceSnapshot) BoundedSource {
	return &snapshotSource{snap: snap, lim: DefaultLimits()}
}

// WithLimits 覆盖该探测源的默认限制（只用于降低上限）。
func (s *snapshotSource) WithLimits(lim Limits) BoundedSource {
	cp := *s
	cp.lim = lim.WithDefaults()
	return &cp
}

// Kind 返回登记类型；探测以内容为准。
func (s *snapshotSource) Kind() domain.FileKind { return s.snap.Kind }

// Path 返回受信快照路径（供 worker 启动时构造 snapshotHandle）。
func (s *snapshotSource) Path() string { return s.snap.Path }

// ReadHead 读取容器开头 n 字节；目录返回 nil。
func (s *snapshotSource) ReadHead(ctx context.Context, n int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fi, err := os.Stat(s.snap.Path)
	if err != nil {
		return nil, newError(ClassTransient, CodeUnreadableSnapshot, "cannot stat snapshot")
	}
	if fi.IsDir() {
		return nil, nil
	}
	if n <= 0 || n > 4096 {
		n = 8
	}
	return readHead(s.snap.Path, n)
}

// List 返回相对包根的条目（目录与 ZIP 共用同一实现）。
func (s *snapshotSource) List(ctx context.Context, maxEntries, maxDepth int) ([]Entry, error) {
	lim := s.lim
	if maxEntries > 0 && maxEntries < lim.MaxZipEntries {
		lim.MaxZipEntries = maxEntries
	}
	if maxDepth > 0 && maxDepth < lim.MaxDepth {
		lim.MaxDepth = maxDepth
	}
	c, err := OpenSnapshot(ctx, s.snap, lim)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Entries(), nil
}

// Read 有界读取单个条目。
func (s *snapshotSource) Read(ctx context.Context, relPath string, maxBytes int64) ([]byte, error) {
	lim := s.lim
	c, err := OpenSnapshot(ctx, s.snap, lim)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Read(ctx, relPath, maxBytes)
}

// dirEntries 是探测用的目录条目（未做包根裁剪），供 probe 的兜底路径使用。
func dirEntries(root string) ([]Entry, error) {
	var out []Entry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		out = append(out, Entry{RelPath: rel, SizeBytes: info.Size()})
		return nil
	})
	if err != nil {
		return nil, newError(ClassTransient, CodeUnreadableSnapshot, "cannot walk snapshot")
	}
	return out, nil
}

// firstEntry 返回满足条件的第一个条目路径。
func firstEntry(entries []Entry, pred func(base string) bool) (string, bool) {
	for _, e := range entries {
		if pred(path.Base(e.RelPath)) {
			return e.RelPath, true
		}
	}
	return "", false
}

// anyEntry 返回满足条件的任意条目（按扩展名/目录判断）。
func anyEntry(entries []Entry, pred func(string) bool) (string, bool) {
	for _, e := range entries {
		if pred(e.RelPath) {
			return e.RelPath, true
		}
	}
	return "", false
}

// isNoStructureError 报告"没有可识别结构"类错误：探测应降级为 unknown 而不是损坏。
func isNoStructureError(err error) bool {
	var ce *CodeError
	if errors.As(err, &ce) {
		return ce.Code == CodeNoModelRoot
	}
	return false
}

// isAmbiguousRootError 报告多候选根：探测仍给出家族但置信度低，解码时再报错。
func isAmbiguousRootError(err error) bool {
	var ce *CodeError
	if errors.As(err, &ce) {
		return ce.Code == CodeAmbiguousRoot
	}
	return false
}
