package app

// 受控原包下载（设计稿 §6，ADR 0003 Task 8）。
//
// 本用例的**唯一**职责是"能不能把这份源包交出去"：可见性、发布状态、来源状态、
// 两道开关、路径守卫、大小上限全部在这里判定，且全部在返回流之前完成——
// HTTP 层一旦发出 200 就不能再改状态码，半截 zip 比 500 更难排查（设计稿 §6 最后一条）。
//
// 路径安全复用仓库既有做法（internal/scanner 的 walker）：以 os.OpenRoot 得到的
// 受信目录句柄为锚，所有 IO 都相对它进行，因此绝对路径/`..`/符号链接逃逸在
// syscall 层面就被拒绝；名字合法性则复用扫描器同一套规则（见 validPackageName）。
// 这里**不**自行拼 `strings.HasPrefix`：字符串前缀判定对 `..`、盘符、UNC、
// 大小写与符号链接全部无效，正是历史越权事故的来源。

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

const (
	// auditPackageDownload 是原包下载的审计动作名（设计稿 §6）。
	auditPackageDownload = "model.package_download"
	// packageZipPrefix 让残留的临时文件一眼可辨：清理脚本按前缀兜底时不会误删别的文件。
	packageZipPrefix = "pkg-"
)

// errUnsafePackagePath 表示来源 rel_path 或包内条目通不过路径守卫。
//
// 只在本文件内使用：对外一律收敛成 domain.ErrNotFound（不可见=不存在，
// 也不回显任何物理路径片段）。
var errUnsafePackagePath = errors.New("app: unsafe package path")

// packageTarget 是通过全部"数据库侧"守卫后解析出的物理目标。
//
// 它与 packageStream 的区别：这里还没有碰文件系统，因此失败时响应完全干净。
type packageTarget struct {
	rootPath string
	relPath  string
	// version 只用于审计 detail（version=<label>）。
	version string
}

// OpenPackage 返回该版本的原包读取流。
//
// 守卫顺序（设计稿 §6，顺序本身是可观察的契约，测试逐条覆盖）：
//
//	可见性(404) → published(409) → 来源 active(409) → 全局开关(403) →
//	根开关(403) → 路径守卫(404) → 大小上限(413)
//
// 为什么开关排在发布状态之后：未发布的版本即便开关打开也不该能下载，
// 因此"先问资源状态、再问策略开关"；若反过来，运维一开开关就会先收到 403 假信号。
func (a *App) OpenPackage(ctx context.Context, p domain.Principal, modelID domain.ModelID) (*domain.PackageStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := a.resolvePackage(ctx, p, modelID)
	if err != nil {
		return nil, err
	}
	stream, err := a.openPackageTarget(ctx, target)
	if err != nil {
		return nil, err
	}

	// 审计在返回流之前落库：写入失败时响应还没开始，客户端拿到 500，
	// 而不是"包已经下载成功但审计里没有记录"这种无法追责的状态。
	detail := packageAuditDetail(target.version, stream.Size)
	if err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		return a.audit(ctx, tx, p, auditPackageDownload, "model", string(modelID), detail)
	}); err != nil {
		_ = stream.Reader.Close()
		return nil, err
	}
	return stream, nil
}

// packageAuditDetail 生成审计 detail：`version=<label> bytes=<n>`（设计稿 §6）。
//
// 没有版本词元的模型把 label 写成 "-"：`version= bytes=949` 在排障时会被当成
// 格式错位（少了字段），而 "-" 明确表示"这个版本没有版本号"。
func packageAuditDetail(label string, size int64) string {
	if label == "" {
		label = "-"
	}
	return fmt.Sprintf("version=%s bytes=%d", label, size)
}

// resolvePackage 在**单个事务快照**内完成全部数据库侧守卫。
//
// 为什么读也要开事务：可见集谓词（domain.VisibilityFilter）只在事务内有效，
// 且"可见 → 状态 → 来源 → 开关"必须看到同一份快照，否则并发重扫/改开关会让
// 判定前后不一致（例如可见性通过后来源被标 missing，仍按旧状态放行）。
//
// 这里不做任何文件 IO：事务不该被一个 500 MiB 目录的遍历拖住（SQLite 单写者下
// 更会阻塞所有写请求），文件系统判定与打包都排在事务提交之后。
func (a *App) resolvePackage(ctx context.Context, p domain.Principal, modelID domain.ModelID) (packageTarget, error) {
	var target packageTarget
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		// Detail 已经内含"不存在与不可见同形"：失败即 404，不再分类，避免侧信道。
		model, err := tx.Models().Detail(ctx, vis, modelID)
		if err != nil {
			return err
		}
		// 未发布（pending_review/rejected/unavailable）与来源不可用共用一个对外码：
		// 前端都只需"刷新后重试/等审核"，区分开来只会泄露版本处于评审的哪个阶段。
		if model.State != domain.ModelPublished {
			return domain.ErrConflict
		}
		source, err := tx.Sources().Get(ctx, model.SourceID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				// 模型可见但来源行不见了：数据不一致，按"源不可用"报，而不是 404
				// （404 会让前端以为是自己拿错了 ID）。
				return domain.ErrConflict
			}
			return err
		}
		if source.Status != domain.SourceActive {
			return domain.ErrConflict
		}
		if !a.cfg.AllowPackageDownload {
			return domain.ErrForbidden
		}
		root, err := tx.Roots().Get(ctx, source.RootID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return domain.ErrConflict
			}
			return err
		}
		// 根级的两道"不允许"统一走 DOWNLOAD_DISABLED（403），与全局开关同码同状态：
		// 语义是"这里不提供下载"，而不是"资源状态冲突"（409 专指状态不允许，
		// 例如版本未发布 / 来源非 active）。
		//   - root.Enabled=false：根被整体停用，其内容既不参与对账也不该继续对外提供；
		//   - root.DownloadEnabled=false：二道收紧（设计稿 §6）。
		// 前者是本任务在 brief 之外补的一条收紧，见任务报告的"偏差"一节。
		if !root.Enabled {
			return domain.ErrForbidden
		}
		if !root.DownloadEnabled {
			return domain.ErrForbidden
		}
		target = packageTarget{rootPath: root.Path, relPath: source.RelPath, version: model.VersionLabel}
		return nil
	})
	if err != nil {
		return packageTarget{}, err
	}
	return target, nil
}

// openPackageTarget 用受信目录句柄打开目标（单文件直传或目录现场打包）。
//
// os.OpenRoot 是 Go 1.24+ 的路径安全原语：返回的句柄只能访问该目录之下的内容，
// `..`、绝对路径、以及指向根外的符号链接都会在 syscall 层被拒绝。
// 这与 internal/scanner 的 walker 用的是同一个锚点，因此"扫描器认可的名字"
// 与"下载器肯发的名字"不会出现两套口径。
func (a *App) openPackageTarget(ctx context.Context, t packageTarget) (*domain.PackageStream, error) {
	rel, err := cleanPackageRel(t.relPath)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	root, err := os.OpenRoot(t.rootPath)
	if err != nil {
		// 根目录被删/无权限：与"目标不存在"同形，不回显物理路径与 OS 错误文本。
		a.log.WarnContext(ctx, "package root unavailable", "err", err)
		return nil, domain.ErrNotFound
	}
	defer root.Close()

	// Lstat 而不是 Stat：符号链接必须被识别出来，而不是被跟随（跟随即逃逸）。
	fi, err := root.Lstat(rel)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	switch mode := fi.Mode(); {
	case mode&fs.ModeSymlink != 0:
		// 扫描期拒绝符号链接，下载期同样拒绝：扫描后有人把它换成链接也必须挡住。
		return nil, domain.ErrNotFound
	case mode.IsRegular():
		return a.openPackageFile(root, rel)
	case mode.IsDir():
		return a.packPackageDir(ctx, root, rel)
	default:
		// 设备/FIFO/socket 等特殊文件：读它们可能阻塞或有无界行为，一律不提供。
		return nil, domain.ErrNotFound
	}
}

// openPackageFile 直传单个源包文件（zip/ysm 容器）。
func (a *App) openPackageFile(root *os.Root, rel string) (*domain.PackageStream, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, domain.ErrNotFound
	}
	// 用打开后的 fd 再 stat 一次：Lstat 与 Open 之间文件可能被替换，
	// 以真正要发送的那个句柄的属性为准（大小判定的依据也来自这里）。
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, domain.ErrNotFound
	}
	if st.Size() > a.cfg.PackageMaxBytes {
		_ = f.Close()
		return nil, domain.ErrPayloadTooLarge
	}
	return &domain.PackageStream{Reader: f, Name: path.Base(rel), Size: st.Size()}, nil
}

// packageEntry 是一个待写入 zip 的条目。
type packageEntry struct {
	// name 是 zip 内条目名：形如 `<包目录名>/<相对路径>`，永远是相对路径，
	// 不含根路径、不含前导 "/"、不含 ".."（解压不会写到目标目录之外）。
	name string
	// rel 是相对根目录的路径，用于经受信句柄读取内容。
	rel string
	dir bool
}

// packPackageDir 把目录现场打成临时 zip 并返回流（流 Close 时删除临时文件）。
//
// 两段式：先只凭目录元数据估算总量（超限在创建临时文件之前返回 413），
// 再真正写 zip 并在写入过程中复查累计字节（防"估算后文件继续变大"）。
func (a *App) packPackageDir(ctx context.Context, root *os.Root, rel string) (*domain.PackageStream, error) {
	base := path.Base(rel)
	if !validPackageName(base) {
		// rel 合法但最后一段不是合法名字（例如根目录自身 "."）：没有可用的附件名。
		return nil, domain.ErrNotFound
	}
	entries, estimated, err := collectPackageEntries(ctx, root, rel, base)
	if err != nil {
		return nil, err
	}
	if estimated > a.cfg.PackageMaxBytes {
		return nil, domain.ErrPayloadTooLarge
	}

	tmpDir := a.cfg.PackageTempDir
	if tmpDir == "" {
		// 仅未走组合根（wire）的嵌入方会走到这里；生产的 <data-dir>/tmp 由 wire 注入。
		tmpDir = os.TempDir()
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, fmt.Errorf("app: create package temp dir: %w", err)
	}
	tmp, err := os.CreateTemp(tmpDir, packageZipPrefix+"*.zip")
	if err != nil {
		return nil, fmt.Errorf("app: create package temp file: %w", err)
	}
	tmpPath := tmp.Name()
	// 失败路径统一从这里清理：少一处 os.Remove，坏包就能把磁盘占满一次。
	discard := func(err error) (*domain.PackageStream, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return nil, err
	}

	size, err := writePackageZip(ctx, tmp, root, entries, a.cfg.PackageMaxBytes)
	if err != nil {
		return discard(err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return discard(fmt.Errorf("app: rewind package temp file: %w", err))
	}
	return &domain.PackageStream{
		Reader: &tempPackageFile{File: tmp, path: tmpPath},
		Name:   base + ".zip",
		Size:   size,
	}, nil
}

// writePackageZip 写入 zip 并返回实际字节数。
//
// ctx 在每个条目开头检查：大目录打包可能持续数十秒，客户端关掉标签页后
// 必须尽快停下并让 defer 清理临时文件（设计稿 §6「流式返回后删除」）。
func writePackageZip(ctx context.Context, dst *os.File, root *os.Root, entries []packageEntry, maxBytes int64) (int64, error) {
	zw := zip.NewWriter(dst)
	var content int64
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if e.dir {
			if _, err := zw.Create(e.name + "/"); err != nil {
				return 0, err
			}
			continue
		}
		w, err := zw.Create(e.name)
		if err != nil {
			return 0, err
		}
		src, err := root.Open(e.rel)
		if err != nil {
			// 收集之后被删/被换成链接：按"源不可用"处理，绝不跟随。
			return 0, domain.ErrNotFound
		}
		st, statErr := src.Stat()
		if statErr != nil || !st.Mode().IsRegular() {
			_ = src.Close()
			return 0, domain.ErrNotFound
		}
		n, copyErr := io.Copy(w, src)
		_ = src.Close()
		if copyErr != nil {
			return 0, copyErr
		}
		content += n
		// 估算与实际写入之间文件可能变大：超过上限就中止（临时文件由调用方删除）。
		if content > maxBytes {
			return 0, domain.ErrPayloadTooLarge
		}
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	// Content-Length 以落盘的实际大小为准（zip 还有头部/目录开销，估算只算净内容）。
	st, err := dst.Stat()
	if err != nil {
		return 0, fmt.Errorf("app: stat package temp file: %w", err)
	}
	return st.Size(), nil
}

// collectPackageEntries 先序遍历包目录，返回条目清单与净内容字节数估算。
//
// 只读元数据（Lstat/ReadDir），不读文件内容：估算阶段的代价与包大小无关，
// 因此"超限"能在创建临时文件之前就被判定。
func collectPackageEntries(ctx context.Context, root *os.Root, rel, base string) ([]packageEntry, int64, error) {
	type job struct{ rel, zipBase string }
	queue := []job{{rel: rel, zipBase: base}}
	var entries []packageEntry
	var total int64

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		cur := queue[0]
		queue = queue[1:]

		dir, err := root.Open(cur.rel)
		if err != nil {
			return nil, 0, fmt.Errorf("app: read package directory: %w", err)
		}
		items, err := dir.ReadDir(-1)
		_ = dir.Close()
		if err != nil {
			return nil, 0, fmt.Errorf("app: read package directory: %w", err)
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })

		for _, item := range items {
			name := item.Name()
			if !validPackageName(name) {
				// 扫描器不会登记这种名字；下载也不肯把它们放进 zip
				// （反斜杠/控制字符在别的平台上会被解压成另一条路径）。
				return nil, 0, domain.ErrNotFound
			}
			childRel := path.Join(cur.rel, name)
			zipName := cur.zipBase + "/" + name
			fi, err := root.Lstat(childRel)
			if err != nil {
				return nil, 0, domain.ErrNotFound
			}
			mode := fi.Mode()
			switch {
			case mode&fs.ModeSymlink != 0:
				// 包内符号链接：内容可能指向根外，zip 里也不该出现"看起来像文件"的链接。
				return nil, 0, domain.ErrNotFound
			case mode.IsDir():
				entries = append(entries, packageEntry{name: zipName, rel: childRel, dir: true})
				queue = append(queue, job{rel: childRel, zipBase: zipName})
			case mode.IsRegular():
				entries = append(entries, packageEntry{name: zipName, rel: childRel})
				total += fi.Size()
			default:
				return nil, 0, domain.ErrNotFound
			}
		}
	}
	return entries, total, nil
}

// cleanPackageRel 校验来源 rel_path 是"根内相对路径"，返回原值（不改写落盘路径）。
//
// 规则与 internal/scanner 的 validName/validRelPath 一致：绝对路径、盘符、UNC、
// 反斜杠、NUL、空段与 "."/".." 段全部拒绝。真正阻止穿越的是 os.Root；
// 这里做的是"早失败并给出统一口径"，同时避免把绝对路径交给 path.Join 之类的函数。
func cleanPackageRel(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) || strings.Contains(rel, `\`) {
		return "", errUnsafePackagePath
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return "", errUnsafePackagePath
	}
	if len(rel) >= 2 && rel[1] == ':' {
		return "", errUnsafePackagePath
	}
	if strings.HasPrefix(rel, "//") {
		return "", errUnsafePackagePath
	}
	for _, seg := range strings.Split(rel, "/") {
		if !validPackageName(seg) {
			return "", errUnsafePackagePath
		}
	}
	return rel, nil
}

// validPackageName 校验单段名字（来源路径的每一段、以及包内每个条目名）。
//
// 与 internal/scanner 的 validName 同一套规则（有意重复十几行而不是导出扫描器内部
// 函数：那个包是"发现"，这里是"分发"，两者的信任边界不同，但判定口径必须一致；
// 差异出现时应由两边的测试同时失败来提醒）。
func validPackageName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	if len(name) >= 2 && name[1] == ':' {
		return false // Windows 盘符（C:...）
	}
	if strings.HasPrefix(name, "//") {
		return false // UNC
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// tempPackageFile 在 Close 时删除临时 zip。
//
// 把删除与关闭绑在一起，是因为调用方只有 Close 一个出口：
// 正常结束、客户端中途断开、审计失败都走到同一处清理，不会有哪条路径"忘了删"。
type tempPackageFile struct {
	*os.File
	path string
}

func (f *tempPackageFile) Close() error {
	err := f.File.Close()
	// 删除失败只影响磁盘占用（<data-dir>/tmp 可按前缀兜底清理），
	// 不覆盖关闭错误：否则调用方会以为文件都没关上。
	_ = os.Remove(f.path)
	return err
}
