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

	// packageEntryOverhead 是 zip 每个条目的固定结构开销估算（字节）。
	//
	// zip 里每个条目有两份头：本地头 30 B + 中央目录项 46 B = 76 B，外加**两处各存一次**
	// 条目名（所以估算里另有 2×len(name)）。60 字符的名字合计约 196 B，与实操经验值
	// 每条目 ~200 B 一致；这里取 200 作为保守下限：宁可把临界包判成 413，也不要交付
	// 一个超出上限的包。
	//
	// 为什么必须有它（fix round 2 / I1）：只累加净内容会低估到离谱——400 个 0 字节文件
	// 实测交付 49,222 B（净内容估算 0 B，是 1024 B 上限的 48 倍）；2000 个 1 字节文件
	// 交付 271,862 B（136 倍）。默认 512 MiB 上限下，约 440 万个空文件就能"合法"超限。
	packageEntryOverhead = 200

	// maxPackageEntries 是单包允许的条目数上限（fix round 2 / I1）。
	//
	// 取值依据：默认上限 512 MiB ÷ 每条目 200 B ≈ 260 万条目是"理论上限"，
	// 但真实整合包（贴图/动画/模型 JSON）是数百到数千条目量级；10000 既容得下超大包，
	// 又把病态输入（目录里上百万个空文件）的堆内存、CPU 与临时磁盘开销钉死——
	// 没有这条上限时，`entries` 切片本身就会先吃掉与条目数同量级的内存。
	maxPackageEntries = 10000

	// packageDirBatch 是逐目录读取的批大小（条）。
	//
	// 用分批 ReadDir 而不是 ReadDir(-1)：后者会把一个目录的全部目录项一次性读进内存，
	// 百万条目的病态目录在"条目数上限"生效之前就已经把堆打满。
	packageDirBatch = 256

	// packageSizeCheckEvery 是写入期复查已落盘字节的间隔（条）。
	//
	// 职责是**资源保护**，不是契约真值：边写边量，发现已经写超了就立刻中止，
	// 免得把一个注定 413 的包继续写到磁盘上（默认上限 512 MiB 时尤其重要）。
	// 契约真值是 zw.Close() 之后的那次复查——原因见 writePackageZip 的注释
	// （deflate 的输出尾部与中央目录都在 Close 时才落盘，写入期 fstat 只能给下界）。
	packageSizeCheckEvery = 64
)

// packageProbeKey 是"这次取包只是探活（HEAD）"的上下文标记类型。
type packageProbeKey struct{}

// WithPackageProbe 标记"这次取包只是探活（HEAD），不是取件"。
//
// 为什么用上下文而不是给 Service.OpenPackage 加参数：Service 是冻结契约（T8 签名），
// 而"是否记审计"是实现细节。语义上 HEAD 与 GET 走完全相同的守卫与打包，
// 只是不写 model.package_download —— 审计记的是"有人取走了包"，
// 探活会污染追责记录（也给了刷审计表的办法）。
func WithPackageProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, packageProbeKey{}, true)
}

// packageProbe 报告本次调用是否只是探活。
func packageProbe(ctx context.Context) bool {
	v, _ := ctx.Value(packageProbeKey{}).(bool)
	return v
}

// errUnsafePackagePath 表示来源 rel_path 或包内条目通不过路径守卫。
//
// 只在本文件内使用：对外一律收敛成 domain.ErrNotFound（不可见=不存在，
// 也不回显任何物理路径片段）。
var errUnsafePackagePath = errors.New("app: unsafe package path")

// ErrPackageTooManyEntries 表示源包条目数超过 maxPackageEntries。
//
// 为什么与"包太大"分开：调 YMM_PACKAGE_MAX_BYTES 解决不了它——条目数上限是资源
// 保护（堆/CPU/临时磁盘），处置是拆分来源或调整上限常量，不是放宽字节上限。
// 对外仍是 413 PAYLOAD_TOO_LARGE（同一个大类），但文案不同，运维才不会被引到错方向。
var ErrPackageTooManyEntries = errors.New("app: package has too many entries")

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
	// HEAD 探活（app.WithPackageProbe）跳过审计：那不是"取走了包"。
	if !packageProbe(ctx) {
		detail := packageAuditDetail(target.version, stream.Size)
		if err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
			return a.audit(ctx, tx, p, auditPackageDownload, "model", string(modelID), detail)
		}); err != nil {
			_ = stream.Reader.Close()
			return nil, err
		}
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
		if vs, vErr := tx.Models().Versions(ctx, vis, modelID); vErr == nil && len(vs) > 0 {
			if m2, dErr := tx.Models().Detail(ctx, vis, vs[0].ModelID); dErr == nil {
				model = m2
			}
		}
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
// 这与 internal/scanner 的 walker 用的是同一个锚点（根内相对路径、拒绝符号链接），
// 但名字规则是**扫描器的超集**：下载侧是产出跨平台 zip 的一方，额外拒绝 Windows
// 非法形态（见 validPackageName）。因此"扫描器登记成功、下载被拒"是可能出现且
// 有意保留的差异，parity 只要求单向（扫描器拒绝的，下载也拒绝，见 TestPackageNameParity）。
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
	entries, estimated, err := a.collectPackageEntries(ctx, root, rel, base)
	if err != nil {
		return nil, err
	}
	if estimated > a.cfg.PackageMaxBytes {
		// 估算已含每条目的结构开销（见 packageEntryOverhead）；真正的上界断言在这里，
		// 因此"400 个 0 字节文件 + 1 KiB 上限"这类包**不会**走到创建临时文件这一步。
		return nil, domain.ErrPayloadTooLarge
	}
	return a.buildTempPackage(base+".zip", func(tmp *os.File) (int64, error) {
		return writePackageZip(ctx, tmp, root, entries, a.cfg.PackageMaxBytes)
	})
}

// buildTempPackage 创建临时 zip、用 build 填充内容，并在**未成功交接**时删除它。
//
// 清理用 defer 而不是在每个失败分支各写一次（fix round 3 / m7）：
// 写入循环依赖 archive/zip 与源文件读取，任何意外 panic 都可能在
// <data-dir>/tmp 留下 pkg-*.zip；defer 覆盖 panic、提前 return、ctx 取消三条路径。
// 只有把流交给调用方（handedOff）之后，删除责任才转给 tempPackageFile.Close。
func (a *App) buildTempPackage(name string, build func(tmp *os.File) (int64, error)) (*domain.PackageStream, error) {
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
	handedOff := false
	defer func() {
		if handedOff {
			return
		}
		// 删除失败只影响磁盘占用（运维可按前缀清理），不覆盖原始错误/panic。
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	size, err := build(tmp)
	if err != nil {
		return nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("app: rewind package temp file: %w", err)
	}
	handedOff = true
	return &domain.PackageStream{
		Reader: &tempPackageFile{File: tmp, path: tmpPath},
		Name:   name,
		Size:   size,
	}, nil
}

// writePackageZip 写入 zip 并返回实际字节数（落盘后的真实大小）。
//
// 三处大小判定，职责不同：
//   - 条目自身上限（st.Size()/n）：单个文件就超过上限时立刻中止，
//     不把几百 MB 白写进临时文件；
//   - 写入期每 packageSizeCheckEvery 条 fstat：**资源保护**，发现已超就停，
//     让"注定失败"的包不要继续占磁盘；
//   - zw.Close() 之后的收尾复查：**契约真值**，"绝不交付超限包"由它保证。
//
// 为什么收尾复查不能省（实测，fix round 2）：archive/zip 在 Close 之前只落了
// 条目数据的一部分——单个 1 MiB 条目 fstat 得 999,776 B，Close 之后是 1,049,037 B
// （差 49,261 B：compress/flate 的输出尾部与中央目录/数据描述符都在 Close 时才写盘）。
// 所以写入期的 fstat 只能给交付字节的**下界**，用它当唯一判据会漏放最后那一段。
//
// ctx 在每个条目开头检查：大目录打包可能持续数十秒，客户端关掉标签页后
// 必须尽快停下并让调用方清理临时文件（设计稿 §6「流式返回后删除」）。
func writePackageZip(ctx context.Context, dst *os.File, root *os.Root, entries []packageEntry, maxBytes int64) (int64, error) {
	zw := zip.NewWriter(dst)
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if e.dir {
			if _, err := zw.Create(e.name + "/"); err != nil {
				return 0, err
			}
		} else {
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
			if st.Size() > maxBytes {
				_ = src.Close()
				return 0, domain.ErrPayloadTooLarge
			}
			n, copyErr := io.Copy(w, src)
			_ = src.Close()
			if copyErr != nil {
				return 0, copyErr
			}
			if n > maxBytes {
				return 0, domain.ErrPayloadTooLarge
			}
		}
		if (i+1)%packageSizeCheckEvery == 0 || i == len(entries)-1 {
			st, err := dst.Stat()
			if err != nil {
				return 0, fmt.Errorf("app: stat package temp file: %w", err)
			}
			if st.Size() > maxBytes {
				return 0, domain.ErrPayloadTooLarge
			}
		}
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	// 收尾复查是**契约真值**：zw.Close() 才把 flate 的输出尾部、每个条目的数据
	// 描述符与中央目录写盘（实测单个 1 MiB 条目差 49,261 B），因此只有这里量到的
	// 才是真正要交付的字节数。fix round 2 的 1 MiB 随机载荷用例钉的就是这一条。
	st, err := dst.Stat()
	if err != nil {
		return 0, fmt.Errorf("app: stat package temp file: %w", err)
	}
	if st.Size() > maxBytes {
		return 0, domain.ErrPayloadTooLarge
	}
	// Content-Length 以落盘的实际大小为准（含 zip 中央目录）。
	return st.Size(), nil
}

// collectPackageEntries 先序遍历包目录，返回条目清单与**含结构开销**的字节估算。
//
// 只读元数据（Lstat/ReadDir），不读文件内容：估算阶段的代价与包内容大小无关，
// 因此"超限"能在创建临时文件之前就被判定。
//
// 三个上界同时生效（fix round 2 / I1）：
//   - 字节估算 = Σ(净内容 + 每条目结构开销)，不是只数净内容（否则 400 个空文件=0 B）；
//   - 条目数 ≤ maxPackageEntries（否则 entries 切片本身先吃掉同量级堆内存）；
//   - 逐目录分批 ReadDir，避免先一次性读入某个病态目录的全部目录项。
//
// 被拒的条目一律打 Warn（只带 zip 相对路径，绝不含根路径/绝对路径）：
// 名字不合规或符号链接时整包 404 是 fail-closed 的正确方向，但"列表里能看见、
// 下载永远 404"如果没有日志，运维只能猜（fix round 3 / m2）。
func (a *App) collectPackageEntries(ctx context.Context, root *os.Root, rel, base string) ([]packageEntry, int64, error) {
	type job struct{ rel, zipBase string }
	queue := []job{{rel: rel, zipBase: base}}
	var entries []packageEntry
	var total int64

	// addEntry 累加估算并在越界时立刻失败（早失败 = 不白走完整棵树）。
	addEntry := func(e packageEntry, nameLen int, content int64) error {
		if len(entries) >= maxPackageEntries {
			return ErrPackageTooManyEntries
		}
		total += content + packageEntryOverhead + int64(2*nameLen)
		if total > a.cfg.PackageMaxBytes {
			return domain.ErrPayloadTooLarge
		}
		entries = append(entries, e)
		return nil
	}
	// reject 记一条可定位的告警（zip 相对路径），再按 fail-closed 返回 404。
	reject := func(zipName, reason string) ([]packageEntry, int64, error) {
		a.log.WarnContext(ctx, "package entry rejected",
			"entry", zipName, "reason", reason)
		return nil, 0, domain.ErrNotFound
	}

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
		for {
			if err := ctx.Err(); err != nil {
				_ = dir.Close()
				return nil, 0, err
			}
			items, readErr := dir.ReadDir(packageDirBatch)
			if len(items) > 0 {
				// 批内排序：小目录（绝大多数）因此是稳定全序，大目录只保证批内有序。
				// zip 条目顺序不影响解压语义，这里只为复现性尽量稳定。
				sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
				for _, item := range items {
					name := item.Name()
					zipName := cur.zipBase + "/" + name
					if !validPackageName(name) {
						_ = dir.Close()
						// 名字规则比扫描器更严（多了 Windows 非法形态），因此会出现
						// "扫描器登记成功、下载被拒"这种情况——必须有 Warn 可查。
						return reject(zipName, "unsafe name")
					}
					childRel := path.Join(cur.rel, name)
					fi, statErr := root.Lstat(childRel)
					if statErr != nil {
						_ = dir.Close()
						return reject(zipName, "stat failed")
					}
					mode := fi.Mode()
					switch {
					case mode&fs.ModeSymlink != 0:
						_ = dir.Close()
						// 包内符号链接：内容可能指向根外，zip 里也不该出现"看起来像文件"的链接。
						return reject(zipName, "symbolic link")
					case mode.IsDir():
						if err := addEntry(packageEntry{name: zipName, rel: childRel, dir: true}, len(zipName)+1, 0); err != nil {
							_ = dir.Close()
							return nil, 0, err
						}
						queue = append(queue, job{rel: childRel, zipBase: zipName})
					case mode.IsRegular():
						if err := addEntry(packageEntry{name: zipName, rel: childRel}, len(zipName), fi.Size()); err != nil {
							_ = dir.Close()
							return nil, 0, err
						}
					default:
						_ = dir.Close()
						return reject(zipName, "special file")
					}
				}
			}
			if readErr != nil {
				_ = dir.Close()
				if errors.Is(readErr, io.EOF) {
					break
				}
				return nil, 0, fmt.Errorf("app: read package directory: %w", readErr)
			}
			if len(items) == 0 {
				break
			}
		}
		_ = dir.Close()
	}
	return entries, total, nil
}

// cleanPackageRel 校验来源 rel_path 是"根内相对路径"，返回原值（不改写落盘路径）。
//
// 规则以 internal/scanner 的 validName/validRelPath 为底，**再加** Windows 非法形态
// （见 validPackageName）：绝对路径、盘符、UNC、反斜杠、NUL、空段与 "."/".." 段、
// 保留设备名、尾随点/空格全部拒绝。真正阻止穿越的是 os.Root；
// 这里做的是"早失败并给出可定位的口径"，同时避免把绝对路径交给 path.Join 之类的函数。
//
// 与扫描器的关系是**单向**的：扫描器拒绝的名字下载一定拒绝，反之不成立
// （TestPackageNameParity 锁这条，不假设两边永远一致——没有自动 parity 机制）。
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
// 规则 = internal/scanner 的 validName + Windows 解压侧的非法形态。为什么是超集：
// 那个包是"发现"（Linux 上能读就算候选），这里是"分发"（交付物要能在 Windows 解压）。
// 两份实现是**有意**的（不导出扫描器内部函数：信任边界不同），没有自动 parity 机制，
// 因此只有单向约束由 TestPackageNameParity 守着：扫描器拒绝的，下载必须也拒绝。
func validPackageName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	if strings.HasPrefix(name, "//") {
		return false // UNC
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	// Windows 解压侧的非法形态（fix round 2）：下载侧是**产出 zip** 的一方，
	// 让这些名字进包，等于把"在 Windows 上解不出来/解到别处"的包交给用户。
	// 这些字符在 Linux 文件名里合法，但 zip 是跨平台的交付物，按最严口径收口。
	if strings.ContainsAny(name, `:*?"<>|`) {
		return false
	}
	// 尾随点/空格：Windows 会静默去掉，导致解压后与条目名不一致（甚至同名覆盖）。
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	// 保留设备名（含带扩展名的形态，如 "CON.txt"）：Windows 无法创建。
	if windowsReservedName(name) {
		return false
	}
	return true
}

// windowsReservedName 报告名字是否是 Windows 保留设备名（大小写不敏感，
// 且以第一个 '.' 之前的主干比较：`NUL.txt` 同样不可创建）。
func windowsReservedName(name string) bool {
	stem := name
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(stem) == 4 {
		switch strings.ToUpper(stem[:3]) {
		case "COM", "LPT":
			return stem[3] >= '1' && stem[3] <= '9'
		}
	}
	return false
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
