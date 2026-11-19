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
	"os"
	"path/filepath"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/formats"
	"github.com/ysm-model-manager/ymm/internal/platform"
	"github.com/ysm-model-manager/ymm/internal/preview"
	"github.com/ysm-model-manager/ymm/internal/scanner"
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
		return nil
	}); err != nil {
		return err
	}

	abs := filepath.Join(rootPath, filepath.FromSlash(src.RelPath))

	// 原包内容变化后，锁在旧摘要上的预览绑定必须立即失效（设计稿 §5.2）。
	if i.Bindings != nil && !i.Clock.Now().IsZero() {
		if _, err := i.Bindings.InvalidateByPackageDigestMismatch(ctx, src.ID, src.ContentDigest, domain.Time(i.Clock.Now())); err != nil {
			return fmt.Errorf("ingest: invalidate stale bindings: %w", err)
		}
	}
	decode := i.decodeSource(ctx, src, abs, trusted)

	now := domain.Time(i.Clock.Now())
	return i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := i.ensureModel(ctx, tx, src, now)
		if err != nil {
			return err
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
				// 发布失败不静默：登记失败诊断，能力降级为 indexed，作业按错误返回。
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
				return fmt.Errorf("ingest: publish preview for %s: %w", rev.ID, err)
			}
		}
		return tx.Models().SetState(ctx, m.ID, domain.ModelPendingReview, nil, &rev.ID, now)
	})
}

// ensureModel 返回该来源对应的模型，不存在则创建。
func (i *Ingester) ensureModel(ctx context.Context, tx app.Tx, src *domain.Source, now time.Time) (*domain.Model, error) {
	m, err := tx.Models().BySource(ctx, src.ID)
	if err == nil {
		return m, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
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
	if _, err := tx.Models().Create(ctx, created); err != nil {
		return nil, err
	}
	return tx.Models().BySource(ctx, src.ID)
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
func (i *Ingester) decodeSource(ctx context.Context, src *domain.Source, abs string, trusted bool) decoded {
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
	snap := formats.SourceSnapshot{Path: abs, Kind: src.FileKind, Digest: src.ContentDigest}

	// `.ysm` 容器：先看头部。受保护容器**只登记索引**——不解密、不猜内容，
	// 也不因为受保护就判损坏（设计稿 §5.2 末段、§5.1「未知新版本不当损坏」）。
	if src.FileKind == domain.FileYSM {
		if head, err := readHead(abs, formats.YSMHeaderLen); err == nil {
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
		// 解码失败不等于来源损坏：保留 probe 结果与诊断，按 only-index 登记。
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
	base := filepath.Base(filepath.FromSlash(src.RelPath))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return string(src.ID)
	}
	return base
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
