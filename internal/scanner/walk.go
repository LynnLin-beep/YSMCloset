package scanner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 资源上限与诊断口径（设计稿 §5.3，Global Constraints：目录深 16、单包输入 512 MiB）。
const (
	// defaultMaxDepth 是目录深度上限（根之下最多 16 层）。
	defaultMaxDepth = 16
	// maxCandidateBytes 是单个候选文件的输入上限（512 MiB）。
	maxCandidateBytes = 512 << 20
	// maxDiagnostics 限制单次对账保留的诊断条数，避免异常目录树造成无界内存。
	maxDiagnostics = 64
)

// 诊断码。对外稳定码；ScopeID 只放规范化相对路径，不含本机物理路径。
const (
	DiagSymlinkRejected     = "SYMLINK_REJECTED"
	DiagSpecialFileRejected = "SPECIAL_FILE_REJECTED"
	DiagPathUnsafe          = "PATH_UNSAFE"
	DiagPathCaseConflict    = "PATH_CASE_CONFLICT"
	DiagDepthExceeded       = "DIR_DEPTH_EXCEEDED"
	DiagDirUnreadable       = "DIR_UNREADABLE"
	DiagEntryUnreadable     = "ENTRY_UNREADABLE"
	// DiagNameNotUTF8 表示条目名不是合法 UTF-8，**无法被存储层表示**（utf8mb4 列），
	// 因此该条目（及其子树）被跳过。区别于其它"不安全名字"：那些是路径穿越风险，
	// 这个是编码问题，处置方式是"把文件改名成 UTF-8"而不是"这里有攻击"。
	DiagNameNotUTF8          = "NAME_NOT_UTF8"
	DiagFileUnreadable       = "FILE_UNREADABLE"
	DiagFileTooLarge         = "FILE_TOO_LARGE"
	DiagScanCancelled        = "SCAN_CANCELLED"
	DiagDiagnosticsTruncated = "DIAGNOSTICS_TRUNCATED"
)

// candidate 是遍历发现的候选来源（尚未与已有来源比对）。
type candidate struct {
	relPath string // 规范化相对路径（/ 分隔，无前导 "./"）
	kind    domain.FileKind
	size    int64
	mtimeNS int64
	// digest 为空表示本轮未计算（ModeQuick，或超限/不可读文件）。
	digest string
}

// inventory 是一次遍历的完整结果。
type inventory struct {
	candidates  []candidate
	complete    bool
	errors      int
	diagnostics []domain.Diagnostic
}

// dirJob 是待遍历目录。
type dirJob struct {
	rel    string // "." 表示根目录
	depth  int
	pkgRel string // 最近的外层候选包目录；空表示不在包目录内
}

// dirChild 是目录项经安全检查后的描述。
type dirChild struct {
	name    string
	rel     string
	isDir   bool
	size    int64
	mtimeNS int64
}

// walker 持有一次遍历的状态。
type walker struct {
	ctx      context.Context
	root     *os.Root
	mode     Mode
	maxDepth int
	inv      inventory
	// descendants 记录每个候选包目录的子孙条目，用于回填目录摘要。
	descendants map[string][]dirEntry
	// truncated 保证 DIAGNOSTICS_TRUNCATED 只追加一次。
	truncated bool
}

// walk 遍历整个根目录，返回候选与完整性结论。
//
// 遍历以受信目录句柄 os.Root 为锚：所有读写都相对该句柄，因此路径穿越/绝对路径
// 无法逃出根；符号链接、特殊文件、大小写冲突与非法条目一律拒绝并计入诊断。
// 任何拒绝或错误都会把 complete 置为 false —— 只有完整成功的对账才允许标记 missing。
func (w *walker) walk() inventory {
	w.inv = inventory{complete: true}
	w.descendants = map[string][]dirEntry{}
	pkgIdx := map[string]int{}

	queue := []dirJob{{rel: ".", depth: 0}}
	for len(queue) > 0 {
		if err := w.ctx.Err(); err != nil {
			w.inv.complete = false
			w.addDiag(DiagScanCancelled, "", "context canceled")
			break
		}

		job := queue[0]
		queue = queue[1:]

		children, ok := w.readDir(job)
		if !ok {
			continue
		}

		pkgRel := job.pkgRel
		if pkgRel == "" && job.rel != "." && looksLikePackage(children) {
			pkgRel = job.rel
			cand := candidate{relPath: job.rel, kind: domain.FileDir}
			if fi, err := w.root.Lstat(job.rel); err == nil {
				cand.size = fi.Size()
				cand.mtimeNS = fi.ModTime().UnixNano()
			}
			pkgIdx[job.rel] = len(w.inv.candidates)
			w.inv.candidates = append(w.inv.candidates, cand)
		}

		for _, ch := range children {
			childDepth := job.depth + 1
			if ch.isDir {
				if pkgRel != "" {
					// 包目录内的子目录只参与目录摘要，不单独登记为来源。
					w.descendants[pkgRel] = append(w.descendants[pkgRel], dirEntry{
						relPath: ch.rel, kind: kindDir, size: ch.size, mtimeNS: ch.mtimeNS,
					})
				}
				if childDepth > w.maxDepth {
					w.inv.complete = false
					w.inv.errors++
					w.addDiag(DiagDepthExceeded, ch.rel, "directory depth limit exceeded")
					continue
				}
				queue = append(queue, dirJob{rel: ch.rel, depth: childDepth, pkgRel: pkgRel})
				continue
			}

			// 普通文件。
			if pkgRel != "" {
				w.descendants[pkgRel] = append(w.descendants[pkgRel], dirEntry{
					relPath: ch.rel, kind: kindFile, size: ch.size, mtimeNS: ch.mtimeNS,
				})
				continue
			}
			kind, ok := candidateKind(ch.name)
			if !ok {
				continue // 扩展名不是候选线索；不作为错误。
			}
			cand := candidate{
				relPath: ch.rel, kind: kind, size: ch.size, mtimeNS: ch.mtimeNS,
			}
			w.fillFileDigest(&cand)
			w.inv.candidates = append(w.inv.candidates, cand)
		}
	}

	// 回填包目录摘要：按规范相对路径排序后哈希，与条目发现顺序无关。
	// 目录摘要只哈希已收集的条目描述，代价很低，因此两种模式都计算：
	// 否则快速模式会漏检包目录内部的深层变化（子文件改动不改变父目录 mtime）。
	for pkgRel, entries := range w.descendants {
		if idx, ok := pkgIdx[pkgRel]; ok {
			w.inv.candidates[idx].digest = digestEntries(entries)
		}
	}

	sort.Slice(w.inv.candidates, func(i, j int) bool {
		return w.inv.candidates[i].relPath < w.inv.candidates[j].relPath
	})
	return w.inv
}

// fillFileDigest 只在全量模式且文件在上限内时为候选计算内容摘要。
func (w *walker) fillFileDigest(cand *candidate) {
	if w.mode != ModeFull {
		return
	}
	if cand.size > maxCandidateBytes {
		w.inv.errors++
		w.addDiag(DiagFileTooLarge, cand.relPath, "file exceeds candidate size limit")
		return
	}
	digest, err := digestFile(w.root, cand.relPath, maxCandidateBytes)
	switch {
	case errors.Is(err, errFileTooLarge):
		w.inv.errors++
		w.addDiag(DiagFileTooLarge, cand.relPath, "file exceeds candidate size limit")
	case err != nil:
		w.inv.complete = false
		w.inv.errors++
		w.addDiag(DiagFileUnreadable, cand.relPath, "cannot read candidate file")
	default:
		cand.digest = digest
	}
}

// readDir 打开目录并返回通过安全检查的子项；任何异常都会记录诊断并影响完整性。
func (w *walker) readDir(job dirJob) ([]dirChild, bool) {
	dir, err := w.root.Open(job.rel)
	if err != nil {
		w.inv.complete = false
		w.inv.errors++
		w.addDiag(DiagDirUnreadable, scopeOf(job.rel), "cannot open directory")
		return nil, false
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		w.inv.complete = false
		w.inv.errors++
		w.addDiag(DiagDirUnreadable, scopeOf(job.rel), "cannot read directory")
		return nil, false
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			// 编码问题，不是路径安全。**不**降级 complete：这个目录里每一条我们都看到了，
			// 只是有一条表示不了——若降级，该根将永远不再把已删来源标成 missing。
			// 点名时用字节转义（`\xb3\xf5...`），否则多个不同的 GBK 名字会被 U+FFFD
			// 折成一模一样的字符串，运维根本找不到是哪个文件。
			w.inv.errors++
			w.addDiag(DiagNameNotUTF8, scopeOf(job.rel), strconv.Quote(name))
			continue
		}
		if !validName(name) {
			w.inv.complete = false
			w.inv.errors++
			w.addDiag(DiagPathUnsafe, scopeOf(job.rel), "rejected unsafe entry name")
			continue
		}
		names = append(names, name)
	}
	names = w.rejectCaseConflicts(job.rel, names)

	children := make([]dirChild, 0, len(names))
	for _, name := range names {
		rel := name
		if job.rel != "." {
			rel = job.rel + "/" + name
		}
		if !validRelPath(rel) {
			w.inv.complete = false
			w.inv.errors++
			w.addDiag(DiagPathUnsafe, scopeOf(job.rel), "rejected unsafe relative path")
			continue
		}

		fi, err := w.root.Lstat(rel)
		if err != nil {
			w.inv.complete = false
			w.inv.errors++
			w.addDiag(DiagEntryUnreadable, rel, "cannot stat entry")
			continue
		}
		mode := fi.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			// 符号链接（含 Windows junction/reparse 的等价形态）一律拒绝：
			// 目录逃逸的主要来源，且不在受信目录树内。
			w.inv.complete = false
			w.inv.errors++
			w.addDiag(DiagSymlinkRejected, rel, "symbolic link rejected")
			continue
		case mode.IsDir():
			children = append(children, dirChild{
				name: name, rel: rel, isDir: true, size: fi.Size(), mtimeNS: fi.ModTime().UnixNano(),
			})
		case mode.IsRegular():
			children = append(children, dirChild{
				name: name, rel: rel, size: fi.Size(), mtimeNS: fi.ModTime().UnixNano(),
			})
		default:
			// 设备、FIFO、socket 等特殊文件不登记。
			w.inv.complete = false
			w.inv.errors++
			w.addDiag(DiagSpecialFileRejected, rel, "special file rejected")
		}
	}
	return children, true
}

// rejectCaseConflicts 剔除规范化（NFKC + case fold）后互相冲突的名字。
//
// 冲突组内所有名字都被拒绝：无法判断哪个是权威条目，任选一个都会让同一物理目录
// 在不同平台映射到不同来源。
func (w *walker) rejectCaseConflicts(dirRel string, names []string) []string {
	groups := make(map[string][]string, len(names))
	keys := make([]string, 0, len(names))
	for _, name := range names {
		key := canonicalKey(name)
		if _, seen := groups[key]; !seen {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], name)
	}
	sort.Strings(keys)

	kept := make([]string, 0, len(names))
	for _, key := range keys {
		group := groups[key]
		if len(group) < 2 {
			kept = append(kept, group[0])
			continue
		}
		w.inv.complete = false
		w.inv.errors++
		sorted := append([]string(nil), group...)
		sort.Strings(sorted)
		w.addDiag(DiagPathCaseConflict, scopeOf(dirRel),
			"case-insensitive name conflict: "+strings.Join(sorted, ", "))
	}
	sort.Strings(kept)
	return kept
}

// addDiag 追加一条诊断；超过上限后只保留一条 DIAGNOSTICS_TRUNCATED。
func (w *walker) addDiag(code, scopeID, message string) {
	if len(w.inv.diagnostics) >= maxDiagnostics {
		if !w.truncated {
			w.truncated = true
			w.inv.diagnostics = append(w.inv.diagnostics, domain.Diagnostic{
				Code: DiagDiagnosticsTruncated, ScopeID: "", Message: "further diagnostics omitted",
			})
		}
		return
	}
	w.inv.diagnostics = append(w.inv.diagnostics, domain.Diagnostic{
		Code: code, ScopeID: scopeID, Message: message,
	})
}

// scopeOf 把根目录 "." 的 scope 归一为空串（不暴露内部表示）。
func scopeOf(rel string) string {
	if rel == "." {
		return ""
	}
	return rel
}

// looksLikePackage 判断目录是否命中「候选包目录」结构（明文目录或包根）。
//
// 只看结构线索，不解析内容、不认扩展名（探测交给 formats）：
// manifest.json / ysm.json，或 geometry*.json。
func looksLikePackage(children []dirChild) bool {
	for _, ch := range children {
		if ch.isDir {
			continue
		}
		name := canonicalKey(ch.name)
		switch {
		case name == "manifest.json", name == "ysm.json":
			return true
		case strings.HasPrefix(name, "geometry") && strings.HasSuffix(name, ".json"):
			return true
		}
	}
	return false
}

// candidateKind 用扩展名作为候选线索（只影响是否登记，不决定格式结论）。
func candidateKind(name string) (domain.FileKind, bool) {
	switch strings.ToLower(path.Ext(name)) {
	case ".ysm":
		return domain.FileYSM, true
	case ".zip":
		return domain.FileZip, true
	}
	return "", false
}

// validName 校验单个目录项名：拒绝分隔符、NUL、控制字符、盘符与 UNC 形态。
func validName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	// 名字必须是合法 UTF-8。理由不是"安全"，而是**表示能力**：rel_path 落在 utf8mb4 列里，
	// 非法字节会被 MariaDB 以 1366 拒收，进而让整笔扫描回滚；SQLite 虽然能存，
	// 后续的组键归一又会把每个非法字节折成 U+FFFD，于是**不同**的 GBK 名字会折成同一个
	// 组键、被误并成"同一模型的多个版本"。所以在边界上就拒绝，两个后端行为一致。
	if !utf8.ValidString(name) {
		return false
	}
	if strings.ContainsAny(name, "/\\") || strings.ContainsRune(name, 0) {
		return false
	}
	if path.IsAbs(name) || isAbsPath(name) {
		return false
	}
	if len(name) >= 2 && name[1] == ':' {
		return false // Windows 盘符（C:...）
	}
	if strings.HasPrefix(name, "//") || strings.HasPrefix(name, `\\`) {
		return false // UNC
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validRelPath 校验规范化相对路径：拒绝绝对路径、盘符、UNC、反斜杠、NUL、
// 空段、"." / ".." 段（条目穿越）。
func validRelPath(rel string) bool {
	if rel == "" || rel == "." {
		return false
	}
	if strings.Contains(rel, `\`) || strings.ContainsRune(rel, 0) {
		return false
	}
	if strings.HasPrefix(rel, "/") || isAbsPath(rel) {
		return false
	}
	if len(rel) >= 2 && rel[1] == ':' {
		return false
	}
	if strings.HasPrefix(rel, "//") || strings.HasPrefix(rel, `\\`) {
		return false
	}
	if strings.HasSuffix(rel, "/") {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if !validName(seg) {
			return false
		}
	}
	return true
}

// isAbsPath 报告是否为 Windows 绝对路径形态（盘符或 UNC 引导）。
func isAbsPath(p string) bool {
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return true
	}
	if len(p) >= 3 && unicode.IsLetter(rune(p[0])) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return false
}
