// Package ingest 把「扫描发现的候选来源」变成可审核的目录记录。
//
// 首版口径（设计稿 §5.1、§5.2、§9 M0/M1）：
//   - 探测（probe）永远执行：按签名与结构判定族/版本，未知新版本登记为 unknown 而不是损坏。
//   - 解码（decode）受 platform.DecodeAllowed 门控：M0/M1 恒关闭，因此能力报告
//     indexed=ok、static/wheel=unavailable，并带 UNTRUSTED_DECODE_DISABLED 诊断。
//   - 结果写入候选版本，模型进入 pending_review；发布必须经管理员审核（catalog.Review）。
package ingest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/formats"
	"github.com/ysm-model-manager/ymm/internal/platform"
	"github.com/ysm-model-manager/ymm/internal/scanner"
)

// Ingester 是 ingest 作业的处理器。
type Ingester struct {
	Store    app.Store
	Clock    app.Clock
	IDs      app.IDGen
	Registry *formats.Registry
	Scanner  *scanner.Scanner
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

// ingestSource 探测来源并登记候选版本。
func (i *Ingester) ingestSource(ctx context.Context, sourceID domain.SourceID) error {
	var (
		src     *domain.Source
		rootPth string
	)
	// 先读元数据（短事务），I/O 与探测在事务外执行，避免长时间占用 SQLite 单写锁。
	err := i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		s, err := tx.Sources().Get(ctx, sourceID)
		if err != nil {
			return err
		}
		src = s
		root, err := tx.Roots().Get(ctx, s.RootID)
		if err != nil {
			return err
		}
		rootPth = root.Path
		return nil
	})
	if err != nil {
		return err
	}

	abs := filepath.Join(rootPth, filepath.FromSlash(src.RelPath))
	match, caps, diags := i.probe(ctx, src, abs)

	now := domain.Time(i.Clock.Now())
	return i.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().BySource(ctx, sourceID)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			created := domain.Model{
				ID:          domain.ModelID(i.IDs.NewID(app.PrefixModel)),
				SourceID:    sourceID,
				DisplayName: displayNameFor(src),
				SearchKey:   searchKeyFor(src),
				State:       domain.ModelPendingReview,
				RowVersion:  1,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if _, err := tx.Models().Create(ctx, created); err != nil {
				return err
			}
			m, err = tx.Models().BySource(ctx, sourceID)
			if err != nil {
				return err
			}
		}
		// 代次取自来源 generation：同一输入只登记一次（作业键已去重，此处再防御一次）。
		if m.CandidateRevisionID != "" {
			existing, err := tx.Revisions().Get(ctx, m.CandidateRevisionID)
			if err == nil && existing.Generation == src.Generation {
				return nil
			}
		}
		rev := domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID:            domain.RevisionID(i.IDs.NewID(app.PrefixRevision)),
				ModelID:       m.ID,
				Generation:    src.Generation,
				FormatFamily:  string(match.Family),
				FormatVersion: match.Version,
				VersionBucket: match.VersionBucket,
				Capability:    caps,
				Diagnostics:   diags,
				CreatedAt:     now,
			},
			InputDigest: src.ContentDigest,
		}
		if err := tx.Revisions().Create(ctx, rev); err != nil {
			return err
		}
		return tx.Models().SetState(ctx, m.ID, domain.ModelPendingReview, nil, &rev.ID, now)
	})
}

// probe 执行探测，并给出能力与诊断。
func (i *Ingester) probe(ctx context.Context, src *domain.Source, abs string) (formats.FormatMatch, domain.CapabilitySet, []domain.Diagnostic) {
	diags := []domain.Diagnostic{}
	sandbox := platform.Probe()
	decodeOK, reason := platform.DecodeAllowed(sandbox)
	if !decodeOK {
		// 记录一次可操作的诊断：解码关闭属于**设计口径**，不是失败。
		diags = append(diags, domain.Diagnostic{Code: platform.UntrustedDecodeReason, Message: reason})
	}
	if i.Registry == nil {
		return formats.FormatMatch{Family: formats.FamilyUnknown}, domain.CapabilitySet{
			Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable,
		}, diags
	}
	var bs formats.BoundedSource
	switch {
	case src.FileKind == domain.FileDir:
		bs = formats.NewDirSource(abs)
	case src.FileKind == domain.FileZip:
		bs = formats.NewFileSource(abs)
	default:
		bs = formats.NewFileSource(abs)
	}
	match, err := i.Registry.Probe(ctx, bs)
	if err != nil {
		diags = append(diags, domain.Diagnostic{Code: "PROBE_FAILED", Message: err.Error()})
		return formats.FormatMatch{Family: formats.FamilyUnknown}, domain.CapabilitySet{
			Indexed: domain.CapabilityPartial, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable,
		}, diags
	}
	caps := domain.CapabilitySet{
		Indexed: domain.CapabilityOK,
		Static:  domain.CapabilityUnavailable,
		Wheel:   domain.CapabilityUnavailable,
	}
	if decodeOK {
		// 解码路径打开后由 preview 发布流程回填 static/wheel；此处保持保守。
		caps.Static = domain.CapabilityUnavailable
	}
	return match, caps, diags
}

// displayNameFor 用来源相对路径的最后一段作为初始显示名；原文保留，不猜语言。
func displayNameFor(src *domain.Source) string {
	base := filepath.Base(filepath.FromSlash(src.RelPath))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return string(src.ID)
	}
	return base
}

// searchKeyFor 生成检索键（NFKC + casefold + 空白折叠）。
func searchKeyFor(src *domain.Source) string {
	return normalizeKey(displayNameFor(src))
}
