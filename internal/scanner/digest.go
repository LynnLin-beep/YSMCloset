package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// 目录摘要的条目种类。文件候选另用 domain.FileKind（zip/ysm），
// 包目录内部条目只用于摘要，不登记为来源。
const (
	kindDir  = "dir"
	kindFile = "file"
)

// errFileTooLarge 表示候选文件超出单包输入上限，不计算摘要。
var errFileTooLarge = errors.New("scanner: candidate file exceeds size limit")

// canonicalKey 返回路径的规范键：NFKC 归一 + Unicode 完整 case fold。
//
// 用途有两个：大小写/全角半角冲突检测（设计稿 §5.3「规范化冲突（包含大小写）」），
// 以及目录条目摘要的稳定排序键。它不改变落盘路径原文。
func canonicalKey(s string) string {
	return cases.Fold().String(norm.NFKC.String(s))
}

// dirEntry 是目录摘要的输入条目（相对候选包目录的路径）。
type dirEntry struct {
	relPath string
	kind    string
	size    int64
	mtimeNS int64
}

// digestFile 读取（受信根句柄内）文件内容并返回小写十六进制 SHA-256。
//
// 通过受信目录句柄 os.Root 读取，因此即使路径被替换也无法读到根外内容；
// maxBytes 是硬上限，超过即返回 errFileTooLarge 而不是无界读取。
func digestFile(root *os.Root, rel string, maxBytes int64) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxBytes {
		return "", errFileTooLarge
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// digestEntries 计算目录条目摘要：按规范相对路径排序后逐个写入，与输入顺序无关。
//
// 每个条目写入 (kind, 规范路径, 大小, mtime 纳秒)，因此目录内任意文件的
// 内容长度或时间戳变化都会改变目录摘要，而单纯的重建顺序不会。
func digestEntries(entries []dirEntry) string {
	sorted := make([]dirEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool {
		ki, kj := canonicalKey(sorted[i].relPath), canonicalKey(sorted[j].relPath)
		if ki != kj {
			return ki < kj
		}
		if sorted[i].relPath != sorted[j].relPath {
			return sorted[i].relPath < sorted[j].relPath
		}
		if sorted[i].kind != sorted[j].kind {
			return sorted[i].kind < sorted[j].kind
		}
		return sorted[i].size < sorted[j].size
	})

	h := sha256.New()
	for _, e := range sorted {
		io.WriteString(h, e.kind)
		h.Write([]byte{0})
		io.WriteString(h, canonicalKey(e.relPath))
		h.Write([]byte{0})
		io.WriteString(h, strconv.FormatInt(e.size, 10))
		h.Write([]byte{0})
		io.WriteString(h, strconv.FormatInt(e.mtimeNS, 10))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}
