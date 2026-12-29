package preview

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

// 发布相关的稳定错误码（放在 domain.FieldError.Field，映射 422）。
const (
	// CodeBundleMismatch：发布包与 IR 的资源清单不一致。
	CodeBundleMismatch = "ARTIFACT_BUNDLE_MISMATCH"
	// CodeBundleSourceMissing：资源既没有内存副本也没有可读来源。
	CodeBundleSourceMissing = "ARTIFACT_SOURCE_MISSING"
	// CodeBundleDigestMismatch：实际字节的摘要与声明不符。
	CodeBundleDigestMismatch = "ARTIFACT_DIGEST_MISMATCH"
)

// RevisionStore 是 Publisher 需要的最小修订仓储能力；app.RevisionRepo 天然满足。
type RevisionStore interface {
	Get(ctx context.Context, id domain.RevisionID) (*domain.ModelRevision, error)
	SetCapability(ctx context.Context, id domain.RevisionID, caps domain.CapabilitySet, diagnostics []domain.Diagnostic) error
}

// ArtifactStore 是 Publisher 需要的最小衍生物仓储能力；app.ArtifactRepo 天然满足。
type ArtifactStore interface {
	Create(ctx context.Context, artifacts []domain.PreviewArtifact) error
	ListByRevision(ctx context.Context, id domain.RevisionID) ([]domain.PreviewArtifact, error)
}

// Bundle 是一个版本要发布的全部内容：已归一 IR + 资源字节 + 能力与诊断。
type Bundle struct {
	IR          []byte
	Resources   []BundleResource
	Capability  domain.CapabilitySet
	Diagnostics []domain.Diagnostic
}

// BundleResource 是一条待发布资源。Data 与 Open 至少给一个。
type BundleResource struct {
	ID        string
	MediaType string
	SizeBytes int64
	SHA256    string
	// Data 是内容内存副本（小纹理场景）。
	Data []byte
	// Open 返回内容来源（例如已复核的解码暂存文件）；发布时按声明长度与摘要复核。
	Open func() (io.ReadCloser, error)
}

// PublisherConfig 配置发布器。
type PublisherConfig struct {
	// Root 是私有预览缓存根目录；暂存、正式与回收目录都在它下面（同卷才能原子 rename）。
	Root string
	// Clock 可注入时钟；nil 用系统时钟。
	Clock app.Clock
	// IDs 生成不透明衍生物 ID；nil 用 crypto/rand 实现。
	IDs app.IDGen
	// Validator 覆盖 IR 校验器；nil 用 NewValidator()。
	Validator *Validator
}

// Publisher 负责"校验 → 同卷暂存 → 原子 rename → 事务登记"的发布流程。
type Publisher struct {
	root      string
	clock     app.Clock
	ids       app.IDGen
	validator *Validator
}

// NewPublisher 构造发布器。
func NewPublisher(cfg PublisherConfig) *Publisher {
	p := &Publisher{root: cfg.Root, clock: cfg.Clock, ids: cfg.IDs, validator: cfg.Validator}
	if p.clock == nil {
		p.clock = systemClock{}
	}
	if p.ids == nil {
		p.ids = cryptoIDGen{}
	}
	if p.validator == nil {
		p.validator = NewValidator()
	}
	return p
}

// Publish 发布一个版本：IR 校验 → 写同卷暂存 → 原子 rename → 事务内登记 + SetCapability。
//
// expectedGen 与版本当前代次不符时返回 domain.ErrPreconditionFailed（旧代次不得发布）。
// 文件先于事务落盘：事务失败只留下孤儿文件（后台回收），不会留下可获取的登记。
func (p *Publisher) Publish(ctx context.Context, tx app.Tx, rev domain.RevisionID, expectedGen int64, bundle Bundle) error {
	if tx == nil {
		return errors.New("preview: publish requires a transaction")
	}
	return p.publish(ctx, tx.Revisions(), tx.Artifacts(), rev, expectedGen, bundle)
}

// publish 是 Publish 的实现，只依赖最小仓储能力（便于用桩测试）。
func (p *Publisher) publish(ctx context.Context, revisions RevisionStore, artifacts ArtifactStore, rev domain.RevisionID, expectedGen int64, bundle Bundle) error {
	if p.root == "" {
		return errors.New("preview: publisher root is not configured")
	}
	if rev == "" {
		return domain.NewValidation(domain.FieldError{Field: "revisionId", Reason: "revision id is required"})
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// 1) 校验 IR（schema + 拓扑 + 唯一 ID + 资源引用 + 数值有限/范围）。
	if _, err := p.validator.Validate(bundle.IR); err != nil {
		return err
	}
	var irModel IR
	if err := decodeIR(bundle.IR, &irModel); err != nil {
		return err
	}

	// 2) 代次 CAS 的前置检查：不符则连文件都不写。
	revision, err := revisions.Get(ctx, rev)
	if err != nil {
		return err
	}
	if revision == nil {
		return domain.ErrNotFound
	}
	if revision.Generation != expectedGen {
		return domain.ErrPreconditionFailed
	}

	// 3) 规划产物并核对发布包与 IR 的一致性。
	plan, err := planArtifacts(irModel, bundle)
	if err != nil {
		return err
	}

	// 4) 同卷暂存：先写 .staging，再原子 rename 到正式目录。
	stagingRoot := filepath.Join(p.root, ".staging")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return fmt.Errorf("preview: create staging root: %w", err)
	}
	tmpDir, err := os.MkdirTemp(stagingRoot, "pub-")
	if err != nil {
		return fmt.Errorf("preview: create staging dir: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	irDigest, err := writeArtifactFile(tmpDir, "ir.json", bytes.NewReader(bundle.IR), int64(len(bundle.IR)), "")
	if err != nil {
		return err
	}
	resourceDigests := make([]string, 0, len(plan.resources))
	for _, item := range plan.resources {
		digest, err := writeArtifactFile(tmpDir, item.relPath, item.source(), item.size, item.sha)
		if err != nil {
			return err
		}
		resourceDigests = append(resourceDigests, digest)
	}

	seg := artifactSegment(rev)
	finalDir := filepath.Join(p.root, "artifacts", seg)
	if err := os.MkdirAll(filepath.Dir(finalDir), 0o700); err != nil {
		return fmt.Errorf("preview: create artifact root: %w", err)
	}
	var retiredOld string
	if _, statErr := os.Stat(finalDir); statErr == nil {
		// 同版本重发：先把旧目录挪进回收区，避免半覆盖。
		trash := filepath.Join(p.root, ".trash")
		if err := os.MkdirAll(trash, 0o700); err != nil {
			return fmt.Errorf("preview: create trash root: %w", err)
		}
		old := filepath.Join(trash, seg+"-"+randomSuffix())
		if err := os.Rename(finalDir, old); err != nil {
			return fmt.Errorf("preview: retire previous artifacts: %w", err)
		}
		retiredOld = old
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		if retiredOld != "" {
			// 新目录原子替换失败：尽力恢复旧目录，不让原有有效预览被误删。
			_ = os.Rename(retiredOld, finalDir)
		}
		return fmt.Errorf("preview: atomic rename staging: %w", err)
	}
	committed = true
	if retiredOld != "" {
		defer os.RemoveAll(retiredOld)
	}

	// 5) 事务内登记：重读代次 + 登记产物 + SetCapability。
	now := p.clock.Now()
	records := make([]domain.PreviewArtifact, 0, len(plan.resources)+1)
	records = append(records, domain.PreviewArtifact{
		ID:         domain.ArtifactID(p.ids.NewID("art")),
		RevisionID: rev,
		Kind:       domain.ArtifactKindIR,
		MediaType:  "application/json",
		SizeBytes:  int64(len(bundle.IR)),
		Digest:     irDigest,
		RelPath:    artifactRelPath(seg, "ir.json"),
		CreatedAt:  now,
	})
	for i, item := range plan.resources {
		records = append(records, domain.PreviewArtifact{
			ID:         resourceArtifactID(rev, item.id, p.ids),
			RevisionID: rev,
			Kind:       "texture",
			MediaType:  item.mediaType,
			SizeBytes:  item.size,
			Digest:     resourceDigests[i],
			RelPath:    artifactRelPath(seg, item.relPath),
			CreatedAt:  now,
		})
	}

	revision, err = revisions.Get(ctx, rev)
	if err != nil {
		return err
	}
	if revision == nil || revision.Generation != expectedGen {
		return domain.ErrPreconditionFailed
	}
	if err := artifacts.Create(ctx, records); err != nil {
		return fmt.Errorf("preview: register artifacts: %w", err)
	}
	if err := revisions.SetCapability(ctx, rev, sanitizeCapabilitiesForPublish(bundle.Capability), bundle.Diagnostics); err != nil {
		return fmt.Errorf("preview: set capability: %w", err)
	}
	return nil
}

// plannedArtifact 是一条待写资源。
type plannedArtifact struct {
	// id 是 IR 里的逻辑资源 ID（如 tex_body）。用它构造与 IR 一致且全局唯一的
	// 衍生物 ID（<revisionID>:<id>），客户端只凭 IR 就能拼出资源 URL。
	id        string
	relPath   string
	mediaType string
	size      int64
	sha       string
	data      []byte
	open      func() (io.ReadCloser, error)
}

func (a plannedArtifact) source() io.Reader {
	if a.open != nil {
		// 调用方负责关闭；这里用一次性 reader 包装（copyArtifact 会关闭）。
		return openOnceReader(a.open)
	}
	return bytes.NewReader(a.data)
}

// artifactPlan 是发布计划。
type artifactPlan struct {
	resources []plannedArtifact
}

// planArtifacts 核对 IR 资源清单与发布包资源，二者必须一一对应。
func planArtifacts(ir IR, bundle Bundle) (artifactPlan, error) {
	byID := make(map[string]BundleResource, len(bundle.Resources))
	for _, res := range bundle.Resources {
		if !schemaIDPattern(res.ID) {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "resource id is not a safe identifier",
			})
		}
		if _, dup := byID[res.ID]; dup {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "duplicate resource id in bundle",
			})
		}
		if res.MediaType != "image/png" && res.MediaType != "image/jpeg" {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "resource media type is not in the first-release whitelist",
			})
		}
		if res.SizeBytes < 0 {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "resource size is negative",
			})
		}
		if res.Data == nil && res.Open == nil {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleSourceMissing, Reason: "resource has neither data nor a source reader",
			})
		}
		byID[res.ID] = res
	}

	plan := artifactPlan{}
	for _, ref := range ir.Resources {
		res, ok := byID[ref.ID]
		if !ok {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "IR references a resource missing from the bundle",
			})
		}
		if res.MediaType != ref.MediaType {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "resource media type disagrees with the IR",
			})
		}
		if res.SizeBytes != ref.Size {
			return artifactPlan{}, domain.NewValidation(domain.FieldError{
				Field: CodeBundleMismatch, Reason: "resource size disagrees with the IR",
			})
		}
		planned := plannedArtifact{
			id:        res.ID,
			relPath:   filepath.ToSlash(filepath.Join("res", res.ID)),
			mediaType: res.MediaType,
			size:      res.SizeBytes,
			sha:       strings.ToLower(res.SHA256),
			data:      res.Data,
			open:      res.Open,
		}
		if res.Data != nil && planned.size == 0 {
			planned.size = int64(len(res.Data))
		}
		plan.resources = append(plan.resources, planned)
		delete(byID, ref.ID)
	}
	if len(byID) != 0 {
		return artifactPlan{}, domain.NewValidation(domain.FieldError{
			Field: CodeBundleMismatch, Reason: "bundle carries resources the IR does not reference",
		})
	}
	return plan, nil
}

// writeArtifactFile 写入一个产物并复核长度与摘要（摘要为空时只记长度）。
func writeArtifactFile(dir, rel string, src io.Reader, size int64, wantSHA string) (string, error) {
	clean, err := safeArtifactRelPath(rel)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(dir, filepath.FromSlash(clean))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", fmt.Errorf("preview: create artifact dir: %w", err)
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("preview: create artifact file: %w", err)
	}
	hasher := sha256.New()
	if closer, ok := src.(io.Closer); ok {
		defer closer.Close()
	}
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), src)
	if copyErr != nil {
		f.Close()
		return "", fmt.Errorf("preview: write artifact: %w", copyErr)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", fmt.Errorf("preview: sync artifact: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("preview: close artifact: %w", err)
	}
	if size >= 0 && written != size {
		return "", domain.NewValidation(domain.FieldError{
			Field: CodeBundleMismatch, Reason: "artifact byte length disagrees with the declared size",
		})
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if wantSHA != "" && wantSHA != digest {
		return "", domain.NewValidation(domain.FieldError{
			Field: CodeBundleDigestMismatch, Reason: "artifact sha256 disagrees with the declared digest",
		})
	}
	return digest, nil
}

// safeArtifactRelPath 只接受缓存目录内的安全相对路径。
func safeArtifactRelPath(rel string) (string, error) {
	if rel == "" {
		return "", domain.NewValidation(domain.FieldError{Field: CodeBundleMismatch, Reason: "artifact path is empty"})
	}
	clean := filepath.ToSlash(filepath.Clean(rel))
	if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") ||
		strings.Contains(clean, "\\") || strings.ContainsRune(clean, 0) {
		return "", domain.NewValidation(domain.FieldError{Field: CodeBundleMismatch, Reason: "artifact path is unsafe"})
	}
	return clean, nil
}

// artifactSegment 把不透明版本 ID 映射成安全的目录名（带短哈希保证唯一）。
func artifactSegment(rev domain.RevisionID) string {
	raw := string(rev)
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	seg := b.String()
	if seg == "" {
		seg = "rev"
	}
	if len(seg) > 40 {
		seg = seg[:40]
	}
	sum := sha256.Sum256([]byte(raw))
	return seg + "-" + hex.EncodeToString(sum[:6])
}

func artifactRelPath(seg, rel string) string {
	return filepath.ToSlash(filepath.Join("artifacts", seg, rel))
}

// sanitizeCapabilitiesForPublish 只接受协议定义的能力取值，空值按 unavailable 处理。
func sanitizeCapabilitiesForPublish(caps domain.CapabilitySet) domain.CapabilitySet {
	norm := func(s domain.CapabilityStatus) domain.CapabilityStatus {
		switch s {
		case domain.CapabilityOK, domain.CapabilityPartial, domain.CapabilityUnavailable:
			return s
		}
		return domain.CapabilityUnavailable
	}
	out := domain.CapabilitySet{
		Indexed: norm(caps.Indexed),
		Static:  norm(caps.Static),
		Wheel:   norm(caps.Wheel),
	}
	if out.Indexed == domain.CapabilityUnavailable {
		out.Indexed = domain.CapabilityOK
	}
	return out
}

// decodeIR 严格解码（拒绝未知字段），与 schema 的 additionalProperties:false 一致。
func decodeIR(raw []byte, out *IR) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return domain.NewValidation(domain.FieldError{Field: CodeSchemaInvalid, Reason: "IR is not decodable"})
	}
	return nil
}

// hashFile 计算文件 sha256。
func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func randomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0"
	}
	return hex.EncodeToString(b[:])
}

// systemClock 是默认时钟。
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

// cryptoIDGen 用 crypto/rand 生成不透明 ID。
type cryptoIDGen struct{}

func (cryptoIDGen) NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("preview: crypto/rand failed: " + err.Error())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// openOnceReader 把 Open 回调适配成 io.Reader（Closer 由写入方关闭）。
type onceReader struct {
	rc io.ReadCloser
}

func openOnceReader(open func() (io.ReadCloser, error)) io.Reader {
	rc, err := open()
	if err != nil {
		return errReader{err: err}
	}
	return &onceReader{rc: rc}
}

func (r *onceReader) Read(p []byte) (int, error) { return r.rc.Read(p) }
func (r *onceReader) Close() error               { return r.rc.Close() }

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// BundleFromDecode 把"已复核的解码结果 + 归一 IR"组装成发布包。
//
// 资源用暂存文件作为来源（Open 惰性打开），避免把纹理整块读进内存；
// 发布时仍会按声明长度与 sha256 复核一遍。
func BundleFromDecode(dec formats.DecodeResult, irJSON []byte) (Bundle, error) {
	bundle := Bundle{
		IR:          irJSON,
		Capability:  dec.Capabilities,
		Diagnostics: dec.Diagnostics,
	}
	resources := make([]BundleResource, 0, len(dec.Resources))
	for _, res := range dec.Resources {
		if res.Kind != formats.ResourceKindTexture {
			continue // 中间模型载荷不进预览缓存
		}
		abs := res.AbsPath
		resources = append(resources, BundleResource{
			ID:        res.ID,
			MediaType: res.MediaType,
			SizeBytes: res.SizeBytes,
			SHA256:    res.SHA256,
			Open: func() (io.ReadCloser, error) {
				return os.Open(abs)
			},
		})
	}
	bundle.Resources = resources
	return bundle, nil
}

// resourceArtifactID 生成资源类衍生物的 ID。
//
// 必须是「版本 + IR 逻辑 ID」的确定性组合：
//   - 全局唯一：artifacts.id 是主键，同一逻辑 ID 会在不同版本反复出现；
//   - 客户端可推导：客户端只拿到 IR，必须能直接拼出资源 URL，因此不能是随机值。
//
// IR 产物本身仍用随机 ID（客户端从不在 URL 里引用它）。
func resourceArtifactID(rev domain.RevisionID, logicalID string, ids app.IDGen) domain.ArtifactID {
	if logicalID == "" {
		return domain.ArtifactID(ids.NewID("art"))
	}
	return domain.ArtifactID(string(rev) + ":" + logicalID)
}
