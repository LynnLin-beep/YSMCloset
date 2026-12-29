// Package ingest 把「扫描发现的候选来源」变成可审核的目录记录。
//
// 口径（设计稿 §5.1、§5.2、§5.3、§9）：
//   - 探测（probe）永远执行：按签名与结构判定族/版本，未知新版本登记为 unknown 而不是损坏。
//   - 解码（decode）有两条合法路径：
//     1. 沙箱可用（platform.DecodeAllowed）→ 直接解码；
//     2. 管理员声明的**可信根**（root.trusted）→ DecodeTrusted，强制附风险诊断。
//     两条都不满足时只做索引（index-only，能力 indexed=ok / static=unavailable）。
//   - 解码成功则生成 ModelIR 并原子发布，能力按实际结果报告 static/wheel。
//   - 结果写入候选版本，模型进入 pending_review；发布必须经管理员审核（catalog.Review）。
package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
	"github.com/LynnLin-beep/YSMCloset/internal/modelversion"
	"github.com/LynnLin-beep/YSMCloset/internal/platform"
	"github.com/LynnLin-beep/YSMCloset/internal/preview"
	"github.com/LynnLin-beep/YSMCloset/internal/scanner"
)

// Ingester 是 ingest 作业的处理器。
type Ingester struct {
	Store     app.Store
	Clock     app.Clock
	IDs       app.IDGen
	Registry  *formats.Registry
	Scanner   *scanner.Scanner
	Publisher *preview.Publisher
	Bindings  app.BindingRepo
	// Log 记录派生动作（自动分组、备注预填）的失败：这些失败不能拖垮 ingest，
	// 但必须能被日志/doctor 发现，否则"分组悄悄没生效"会长期隐身。nil → slog.Default()。
	Log *slog.Logger
}

// log 返回可用的日志器（零值可用）。
func (i *Ingester) log() *slog.Logger {
	if i.Log == nil {
		return slog.Default()
	}
	return i.Log
}

// Handle 处理一个作业（scan_root 或 ingest_source）。
func (i *Ingester) Handle(ctx context.Context, job *domain.Job) error {
	switch job.Kind {
	case domain.JobScanRoot:
		if i.Scanner == nil {
			return errors.New("ingest: scanner not configured")
		}
		_, err := i.Scanner.Reconcile(ctx, domain.RootID(job.Payload), scanner.ModeFull)
		return err
	case domain.JobIngestSource:
		return i.ingestSource(ctx, domain.SourceID(job.Payload))
	default:
		return fmt.Errorf("ingest: unknown job kind %q", job.Kind)
	}
}

// ingestSource 探测（必要时解码）并登记候选版本。
func (i *Ingester) ingestSource(ctx context.Context, sourceID domain.SourceID) error {
	var (
		src      *domain.Source
		rootPath string
		trusted  bool
		// newModel 表示这个来源还没有模型：备注预填只写新行（见下面的说明）。
		newModel bool
	)
	// 先读元数据（短事务），I/O 与探测在事务外执行，避免长时间占用 SQLite 单写锁。
	if err := i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		s, err := tx.Sources().Get(ctx, sourceID)
		if err != nil {
			return err
		}
		src = s
		root, err := tx.Roots().Get(ctx, s.RootID)
		if err != nil {
			return err
		}
		rootPath = root.Path
		trusted = root.Trusted
		// 顺带判断是否已有模型。为什么在这里判：备注预填要读清单（I/O），
		// 而 HTTP/文件 I/O 不该进事务；重扫 20k 个模型时若每次都为读清单多走一遍
		// 容器遍历，那点预填收益会被 I/O 成本吃掉。
		if _, mErr := tx.Models().BySource(ctx, s.ID); mErr != nil {
			if !errors.Is(mErr, domain.ErrNotFound) {
				return mErr
			}
			newModel = true
		}
		return nil
	}); err != nil {
		return err
	}

	abs := filepath.Join(rootPath, filepath.FromSlash(src.RelPath))
	snap := formats.SourceSnapshot{Path: abs, Kind: src.FileKind, Digest: src.ContentDigest}

	// 原包内容变化后，锁在旧摘要上的预览绑定必须立即失效（设计稿 §5.2）。
	if i.Bindings != nil && !i.Clock.Now().IsZero() {
		if _, err := i.Bindings.InvalidateByPackageDigestMismatch(ctx, src.ID, src.ContentDigest, domain.Time(i.Clock.Now())); err != nil {
			return fmt.Errorf("ingest: invalidate stale bindings: %w", err)
		}
	}
	decode := i.decodeSource(ctx, src, snap, trusted)
	if err := ctx.Err(); err != nil {
		return err
	}

	// 备注预填（设计稿 §7）：只在新模型上做。读不到清单就留空——不编造。
	// 只在新建时写还有一层原因：ModelRepo 没有读 notes 的端口（domain.Model 不带该字段），
	// 重扫时无法判断"备注是否为空"，贸然写入会覆盖用户编辑的内容。
	engineRequirement := ""
	if newModel {
		if info, err := formats.ReadManifestInfo(ctx, snap, formats.Limits{}); err != nil {
			// 受保护 .ysm、清单损坏等：预填是尽力而为，留空即可（降为 Debug，避免索引型来源刷屏）。
			i.log().DebugContext(ctx, "ingest: manifest unreadable for notes prefill", "source", src.ID, "err", err)
		} else {
			engineRequirement = info.Requirement()
		}
	}

	now := domain.Time(i.Clock.Now())
	var publishErr error
	txErr := i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, created, err := i.ensureModel(ctx, tx, src, now)
		if err != nil {
			return err
		}
		// 每次处理模型都同步组归属：改名后版本词元消失时也要把归属解除（ADR 0003 §9）。
		i.syncGroup(ctx, tx, src, m, now)
		if created && engineRequirement != "" {
			i.prefillNotes(ctx, tx, m, engineRequirement, now)
		}
		// 同一输入只登记一次（作业键已去重，这里再按代次防御一次）。
		if m.CandidateRevisionID != "" {
			if existing, getErr := tx.Revisions().Get(ctx, m.CandidateRevisionID); getErr == nil && existing.Generation == src.Generation {
				return nil
			}
		}
		rev := domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID:            domain.RevisionID(i.IDs.NewID(app.PrefixRevision)),
				ModelID:       m.ID,
				Generation:    src.Generation,
				FormatFamily:  string(decode.match.Family),
				FormatVersion: decode.match.Version,
				VersionBucket: decode.match.VersionBucket,
				Capability:    decode.caps,
				Diagnostics:   decode.diags,
				CreatedAt:     now,
			},
			InputDigest: src.ContentDigest,
		}
		if err := tx.Revisions().Create(ctx, rev); err != nil {
			return err
		}
		// 有可发布产物时立即发布（版本仍处于候选，未发布预览的对外读取由发布指针控制）。
		if decode.result != nil && i.Publisher != nil {
			if err := i.publish(ctx, tx, m, rev, *decode.result); err != nil {
				// 发布失败不静默：登记失败诊断，能力降级为 indexed，先提交事务再对外返回错误；
				// 若直接在 WithTx 回调里返回错误，SQL 事务回滚会把刚写下的失败诊断一并抹掉。
				diags := append(rev.Diagnostics, domain.Diagnostic{
					Code:    "PREVIEW_PUBLISH_FAILED",
					Message: err.Error(),
				})
				if setErr := tx.Revisions().SetCapability(ctx, rev.ID, domain.CapabilitySet{
					Indexed: domain.CapabilityOK,
					Static:  domain.CapabilityUnavailable,
					Wheel:   domain.CapabilityUnavailable,
				}, diags); setErr != nil {
					return setErr
				}
				if stateErr := tx.Models().SetState(ctx, m.ID, domain.ModelPendingReview, nil, &rev.ID, now); stateErr != nil {
					return stateErr
				}
				publishErr = fmt.Errorf("ingest: publish preview for %s: %w", rev.ID, err)
				return nil
			}
		}
		return tx.Models().SetState(ctx, m.ID, domain.ModelPendingReview, nil, &rev.ID, now)
	})
	if txErr != nil {
		return txErr
	}
	return publishErr
}

// ensureModel 返回该来源对应的模型，不存在则创建；第二个返回值报告是否是本次新建。
func (i *Ingester) ensureModel(ctx context.Context, tx app.Tx, src *domain.Source, now time.Time) (*domain.Model, bool, error) {
	m, err := tx.Models().BySource(ctx, src.ID)
	if err == nil {
		return m, false, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return nil, false, err
	}
	name := displayNameFor(src)
	created := domain.Model{
		ID:          domain.ModelID(i.IDs.NewID(app.PrefixModel)),
		SourceID:    src.ID,
		DisplayName: name,
		SearchKey:   normalizeKey(name),
		State:       domain.ModelPendingReview,
		RowVersion:  1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	// Create 的 created=false 表示并发插入抢先（ON CONFLICT DO NOTHING）：
	// 此时借用已有的行，不能把"别人刚建的模型"当成新行去预填备注。
	isNew, err := tx.Models().Create(ctx, created)
	if err != nil {
		return nil, false, err
	}
	m, err = tx.Models().BySource(ctx, src.ID)
	if err != nil {
		return nil, false, err
	}
	return m, isNew, nil
}

// notesRequirementPrefix 是备注预填的固定前缀（设计稿 §7 的原文写法）。
const notesRequirementPrefix = "引擎要求：≥ "

// maxNotesRunes 与 models.notes 的列宽（VARCHAR(1000)）一致。
const maxNotesRunes = 1000

// syncGroup 计算并写入组归属（自动分组）。
//
// 失败只记 warning、不返回错误：分组是派生信息，不该让一次已经成功的探测与登记
// 因为组表写不进去而失败（裁决 5）。代价是失败必须留痕，否则分组会悄悄不生效。
func (i *Ingester) syncGroup(ctx context.Context, tx app.Tx, src *domain.Source, m *domain.Model, now time.Time) {
	key, title, label, sort, nameErr := groupAssignment(src)
	if nameErr != nil {
		// 取不到名字末段（相对路径为空/只剩分隔符）：按"无版本"处理，
		// 空组键 = 解除归属。猜一个组键的代价（并错组）比不分组大得多。
		i.log().WarnContext(ctx, "ingest: cannot derive group key", "model", m.ID, "source", src.ID, "err", nameErr)
	}
	if err := tx.Models().AssignGroup(ctx, m.ID, key, title, label, sort, now); err != nil {
		i.log().WarnContext(ctx, "ingest: assign group failed",
			"model", m.ID, "source", src.ID, "groupKey", key, "versionLabel", label, "err", err)
	}
}

// groupAssignment 由来源相对路径算出组归属四元组。
//
// **只有认出显式版本词元才给组键**（ADR 0003 §1）：无版本号时返回全空，
// AssignGroup 在空组键下只做"解除归属"而不建组。若把无版本的名称当组键，
// 每个模型都会变成一个 size=1 的组，版本下拉里还会多出一个"没有版本号"的假版本。
func groupAssignment(src *domain.Source) (key, title, label string, sort int64, err error) {
	base, err := sourceBaseName(src.RelPath)
	if err != nil {
		return "", "", "", 0, err
	}
	parsed := modelversion.Parse(modelversion.DefaultPolicy(), base)
	if !parsed.HasVersion {
		return "", "", "", 0, nil
	}
	return parsed.GroupKey, parsed.Title, parsed.VersionLabel, parsed.VersionSort, nil
}

// prefillNotes 把清单声明的引擎要求写成备注（`引擎要求：≥ <值>`）。
//
// 失败只记 warning：备注是辅助信息，且 Spec §7 的承诺是"尽力而为"。
func (i *Ingester) prefillNotes(ctx context.Context, tx app.Tx, m *domain.Model, requirement string, now time.Time) {
	notes := notesRequirementPrefix + requirement
	if len([]rune(notes)) > maxNotesRunes {
		// 清单可能声明一个离谱长的版本串；超长就放弃预填，而不是截断成半句假信息。
		i.log().WarnContext(ctx, "ingest: notes prefill too long, skipped",
			"model", m.ID, "runes", len([]rune(notes)))
		return
	}
	if _, err := tx.Models().PatchMetadata(ctx, m.ID, m.RowVersion, domain.MetadataPatch{Notes: &notes}, now); err != nil {
		i.log().WarnContext(ctx, "ingest: prefill notes failed", "model", m.ID, "err", err)
	}
}

// publish 生成 ModelIR 并原子发布，同时按实际结果更新能力。
func (i *Ingester) publish(ctx context.Context, tx app.Tx, m *domain.Model, rev domain.ModelRevision, dec formats.DecodeResult) error {
	irJSON, err := preview.Normalize(dec.Model, preview.IDs{ModelID: m.ID, RevisionID: rev.ID})
	if err != nil {
		return err
	}
	bundle, err := preview.BundleFromDecode(dec, irJSON)
	if err != nil {
		return err
	}
	// 可信根路径下 decoding 没有隔离，能力里明确保留风险诊断。
	if err := i.Publisher.Publish(ctx, tx, rev.ID, rev.Generation, bundle); err != nil {
		return err
	}
	return nil
}

// decoded 是解码（或降级）后的结果汇总。
type decoded struct {
	match  formats.FormatMatch
	caps   domain.CapabilitySet
	diags  []domain.Diagnostic
	result *formats.DecodeResult
}

// decodeSource 决定走解码还是只索引，并把理由写进诊断。
func (i *Ingester) decodeSource(ctx context.Context, src *domain.Source, snap formats.SourceSnapshot, trusted bool) decoded {
	out := decoded{
		caps: domain.CapabilitySet{
			Indexed: domain.CapabilityOK,
			Static:  domain.CapabilityUnavailable,
			Wheel:   domain.CapabilityUnavailable,
		},
		diags: []domain.Diagnostic{},
	}
	if i.Registry == nil {
		return out
	}

	// `.ysm` 容器：先看头部。受保护容器**只登记索引**——不解密、不猜内容，
	// 也不因为受保护就判损坏（设计稿 §5.2 末段、§5.1「未知新版本不当损坏」）。
	if src.FileKind == domain.FileYSM {
		if head, err := readHead(snap.Path, formats.YSMHeaderLen); err == nil {
			if header, ok := formats.ProbeYSMHeader(head); ok {
				out.match = header.Match
				out.diags = append(out.diags, header.Diagnostics...)
				if header.Protected {
					out.caps = header.Capabilities // 恒为仅索引
					return out
				}
			}
		}
	}

	// 未可信时先看沙箱能力；不可沙箱则只探测，保持 fail-closed。
	if !trusted {
		if allowed, reason := i.Registry.DecodeAllowed(); !allowed {
			out.diags = append(out.diags, domain.Diagnostic{Code: platform.UntrustedDecodeReason, Message: reason})
			if m, err := i.Registry.Probe(ctx, snapshotSource(snap)); err == nil {
				out.match = m
			}
			return out
		}
	}

	var (
		res formats.DecodeResult
		err error
	)
	if trusted {
		res, err = i.Registry.DecodeTrusted(ctx, snap, formats.Limits{})
	} else {
		res, err = i.Registry.Decode(ctx, snap, formats.Limits{})
	}
	if err != nil {
		if ctx.Err() != nil {
			return out
		}
		// 解码失败不等于来源损坏：保留已有诊断与 probe 结果，按 only-index 登记。
		out.diags = append(out.diags, res.Diagnostics...)
		out.diags = append(out.diags, domain.Diagnostic{Code: "DECODE_FAILED", Message: err.Error()})
		out.match = res.Match
		if out.match.Family == "" {
			if m, probeErr := i.Registry.Probe(ctx, snapshotSource(snap)); probeErr == nil {
				out.match = m
			}
		}
		if res.Capabilities.Static == domain.CapabilityOK {
			// 极端情况下部分产物可用：如实上报。
			out.caps = res.Capabilities
			out.result = &res
		}
		return out
	}
	out.match = res.Match
	out.caps = res.Capabilities
	out.diags = res.Diagnostics
	out.result = &res
	return out
}

// snapshotSource 用快照构造探测源（与 registry 的 SourceSnapshot 对齐）。
func snapshotSource(snap formats.SourceSnapshot) formats.BoundedSource {
	return formats.NewSnapshotSource(snap)
}

// displayNameFor 用来源相对路径的最后一段作为初始显示名；原文保留，不猜语言。
func displayNameFor(src *domain.Source) string {
	if base, err := sourceBaseName(src.RelPath); err == nil {
		return base
	}
	return string(src.ID)
}

// sourceBaseName 取来源相对路径的最后一段（单段），失败返回错误。
//
// 为什么必须是单段：modelversion.Parse 只认"名称末段的版本词元"，传整串路径不会报错，
// 但 "/" 不是版本分隔符，组键会把目录名一起算进去——同一个模型只是放在不同目录里
// 就会被拆成两个组，而且没有任何报错。Windows 反斜杠同样先归一成 "/"。
func sourceBaseName(relPath string) (string, error) {
	rel := strings.ReplaceAll(filepath.ToSlash(relPath), `\`, "/")
	base := path.Base(rel)
	if base == "" || base == "." || base == "/" {
		return "", fmt.Errorf("ingest: source rel path %q has no name segment", relPath)
	}
	// 断言：取末段之后不该再有分隔符残留。这不是防御性冗余——调用方将来换成
	// strings.LastIndex 之类的实现时，这条断言会把"组键里混进目录名"的回归当场挡住。
	if strings.ContainsAny(base, `/\`) {
		return "", fmt.Errorf("ingest: source name %q still contains a path separator", base)
	}
	return base, nil
}

// readHead 读取文件开头最多 n 字节；不足 n 字节时返回实际长度（不补零）。
func readHead(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:read], nil
}
