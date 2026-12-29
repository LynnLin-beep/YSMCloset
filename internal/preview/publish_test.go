package preview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

var updateGolden = flag.Bool("update", false, "update golden files")

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(m.Run())
}

// --- 最小仓储桩（不依赖 internal/persistence/sqlite：并行 shard 在写） ---

type fakeRevisions struct {
	rev      *domain.ModelRevision
	getErr   error
	cap      domain.CapabilitySet
	diags    []domain.Diagnostic
	capCalls int
	capErr   error
}

func (f *fakeRevisions) Get(ctx context.Context, id domain.RevisionID) (*domain.ModelRevision, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.rev == nil {
		return nil, domain.ErrNotFound
	}
	return f.rev, nil
}

func (f *fakeRevisions) Create(ctx context.Context, r domain.ModelRevision) error { return nil }

func (f *fakeRevisions) ListByModel(ctx context.Context, id domain.ModelID) ([]domain.ModelRevision, error) {
	return nil, nil
}

func (f *fakeRevisions) CandidateForSource(ctx context.Context, id domain.SourceID) (*domain.ModelRevision, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeRevisions) Publish(ctx context.Context, id domain.RevisionID, expectedGeneration int64, now time.Time) error {
	return nil
}

func (f *fakeRevisions) SetCapability(ctx context.Context, id domain.RevisionID, caps domain.CapabilitySet, diagnostics []domain.Diagnostic) error {
	f.capCalls++
	f.cap = caps
	f.diags = diagnostics
	return f.capErr
}

type fakeArtifacts struct {
	created   []domain.PreviewArtifact
	createErr error
}

func (f *fakeArtifacts) Create(ctx context.Context, artifacts []domain.PreviewArtifact) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, artifacts...)
	return nil
}

func (f *fakeArtifacts) ListByRevision(ctx context.Context, id domain.RevisionID) ([]domain.PreviewArtifact, error) {
	return f.created, nil
}

func (f *fakeArtifacts) Get(ctx context.Context, id domain.ArtifactID) (*domain.PreviewArtifact, error) {
	return nil, domain.ErrNotFound
}

// fakeTx 只实现 Publisher 用到的仓储；其余方法若被调用会 panic（nil 嵌入接口）。
type fakeTx struct {
	app.Tx
	revs *fakeRevisions
	arts *fakeArtifacts
}

func (f fakeTx) Revisions() app.RevisionRepo { return f.revs }
func (f fakeTx) Artifacts() app.ArtifactRepo { return f.arts }

func newFixtureTx(generation int64) fakeTx {
	return fakeTx{
		revs: &fakeRevisions{rev: &domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{ID: "rev-alpha", ModelID: "model-alpha", Generation: generation},
		}},
		arts: &fakeArtifacts{},
	}
}

// fixtureBundle 用真实解码结果构造发布包（IR + 纹理）。
func fixtureBundle(t *testing.T) Bundle {
	t.Helper()
	raw := loadRaw(t, fixtureAlpha, domain.FileDir)
	irBytes, err := Normalize(raw, IDs{ModelID: "model-alpha", RevisionID: "rev-alpha"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	var resources []BundleResource
	for _, tex := range raw.Textures {
		sum := sha256.Sum256(tex.Data)
		resources = append(resources, BundleResource{
			ID:        tex.ID,
			MediaType: tex.MediaType,
			SizeBytes: int64(len(tex.Data)),
			SHA256:    hex.EncodeToString(sum[:]),
			Data:      tex.Data,
		})
	}
	return Bundle{
		IR:          irBytes,
		Resources:   resources,
		Capability:  raw.Capabilities,
		Diagnostics: raw.Diagnostics,
	}
}

func TestPublishRegistersArtifactsAndCapability(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	bundle := fixtureBundle(t)

	if err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle); err != nil {
		t.Fatalf("Publish error = %v", err)
	}
	if len(tx.arts.created) != 2 {
		t.Fatalf("registered artifacts = %+v, want ir + texture", tx.arts.created)
	}
	if tx.revs.capCalls != 1 {
		t.Fatalf("SetCapability calls = %d, want 1", tx.revs.capCalls)
	}
	if tx.revs.cap.Static != domain.CapabilityOK {
		t.Fatalf("capability = %+v, want static ok", tx.revs.cap)
	}

	var sawIR, sawTexture bool
	for _, art := range tx.arts.created {
		if art.RevisionID != "rev-alpha" {
			t.Fatalf("artifact revision = %q", art.RevisionID)
		}
		if !strings.HasPrefix(art.RelPath, "artifacts/") {
			t.Fatalf("artifact relPath = %q, want artifacts/ prefix", art.RelPath)
		}
		abs := filepath.Join(root, filepath.FromSlash(art.RelPath))
		body, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("artifact %q not on disk: %v", art.RelPath, err)
		}
		if int64(len(body)) != art.SizeBytes {
			t.Fatalf("artifact %q size = %d, registered %d", art.RelPath, len(body), art.SizeBytes)
		}
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != art.Digest {
			t.Fatalf("artifact %q digest mismatch", art.RelPath)
		}
		switch art.Kind {
		case domain.ArtifactKindIR:
			sawIR = true
			if _, err := NewValidator().Validate(body); err != nil {
				t.Fatalf("published IR does not validate: %v", err)
			}
		case "texture":
			sawTexture = true
			if art.MediaType != "image/png" {
				t.Fatalf("texture mediaType = %q", art.MediaType)
			}
		default:
			t.Fatalf("unexpected artifact kind %q", art.Kind)
		}
		if art.ID == "" {
			t.Fatal("artifact ID is empty")
		}
	}
	if !sawIR || !sawTexture {
		t.Fatalf("artifacts = %+v, want both ir and texture", tx.arts.created)
	}

	// 暂存区不得残留（原子 rename 之后清空）。
	stagingRoot := filepath.Join(root, ".staging")
	if entries, err := os.ReadDir(stagingRoot); err == nil && len(entries) != 0 {
		t.Fatalf("staging leftovers = %v", entries)
	}
}

func TestPublishPreconditionFailed(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)

	err := p.Publish(context.Background(), tx, "rev-alpha", 6, fixtureBundle(t))
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("error = %v, want domain.ErrPreconditionFailed", err)
	}
	if len(tx.arts.created) != 0 {
		t.Fatalf("artifacts registered despite generation mismatch: %+v", tx.arts.created)
	}
	if entries, readErr := os.ReadDir(filepath.Join(root, "artifacts")); readErr == nil && len(entries) != 0 {
		t.Fatalf("files written despite generation mismatch: %v", entries)
	}
}

func TestPublishRejectsInvalidIR(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	bundle := fixtureBundle(t)
	bundle.IR = []byte(`{"schema":"ysmcloset.preview/2"}`)

	err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle)
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("error = %v, want domain.ErrValidation", err)
	}
	if len(tx.arts.created) != 0 {
		t.Fatalf("artifacts registered for invalid IR: %+v", tx.arts.created)
	}
	if entries, readErr := os.ReadDir(filepath.Join(root, "artifacts")); readErr == nil && len(entries) != 0 {
		t.Fatalf("files written for invalid IR: %v", entries)
	}
}

func TestPublishRejectsBundleMismatch(t *testing.T) {
	cases := map[string]func(*Bundle){
		"missing texture": func(b *Bundle) { b.Resources = nil },
		"extra resource": func(b *Bundle) {
			body := []byte("extra")
			sum := sha256.Sum256(body)
			b.Resources = append(b.Resources, BundleResource{
				ID: "orphan", MediaType: "image/png", SizeBytes: int64(len(body)),
				SHA256: hex.EncodeToString(sum[:]), Data: body,
			})
		},
		"bad media type": func(b *Bundle) { b.Resources[0].MediaType = "image/webp" },
		"unsafe id":      func(b *Bundle) { b.Resources[0].ID = "../evil" },
		"size mismatch":  func(b *Bundle) { b.Resources[0].SizeBytes = b.Resources[0].SizeBytes + 1 },
	}
	for name, mutate := range cases {
		root := t.TempDir()
		p := NewPublisher(PublisherConfig{Root: root})
		tx := newFixtureTx(7)
		bundle := fixtureBundle(t)
		mutate(&bundle)
		err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle)
		if err == nil {
			t.Fatalf("%s: Publish = nil error, want rejection", name)
		}
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("%s: error = %v, want domain.ErrValidation", name, err)
		}
		if len(tx.arts.created) != 0 {
			t.Fatalf("%s: artifacts registered: %+v", name, tx.arts.created)
		}
	}
}

// 重复发布同一版本要能覆盖旧目录（崩溃重试路径），且旧文件不再被引用。
func TestPublishReplacesExistingArtifacts(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	bundle := fixtureBundle(t)
	if err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle); err != nil {
		t.Fatalf("first Publish error = %v", err)
	}
	tx2 := newFixtureTx(7)
	if err := p.Publish(context.Background(), tx2, "rev-alpha", 7, bundle); err != nil {
		t.Fatalf("second Publish error = %v", err)
	}
	if len(tx2.arts.created) != 2 {
		t.Fatalf("second publish artifacts = %+v", tx2.arts.created)
	}
	for _, art := range tx2.arts.created {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(art.RelPath))); err != nil {
			t.Fatalf("artifact %q missing after republish: %v", art.RelPath, err)
		}
	}
}

// 事务登记失败时不得留下"看起来已发布"的登记，文件成为孤儿由后台回收。
func TestPublishTxFailureSurfaces(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	tx.arts.createErr = errors.New("db down")
	err := p.Publish(context.Background(), tx, "rev-alpha", 7, fixtureBundle(t))
	if err == nil {
		t.Fatal("Publish with failing artifact repo = nil error")
	}
	if len(tx.arts.created) != 0 {
		t.Fatalf("artifacts recorded despite failure: %+v", tx.arts.created)
	}
}

// 校验器必须能拦住"发布前 IR 里已有坏引用"的情况（防止半成品登记）。
func TestPublishRejectsDanglingResource(t *testing.T) {
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	bundle := fixtureBundle(t)
	dangling := strings.Replace(string(bundle.IR), `"resourceId":"texture"`, `"resourceId":"texture_ghost"`, 1)
	bundle.IR = []byte(dangling)
	err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle)
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("error = %v, want domain.ErrValidation", err)
	}
}

var _ = formats.CodeBrokenAnimation

// BundleFromDecode 是给组装层用的便捷函数：资源以暂存文件为来源，发布时复核。
func TestBundleFromDecodePublishes(t *testing.T) {
	dir := t.TempDir()
	body, err := os.ReadFile(filepath.Join(fixtureAlpha, "texture.png"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "texture.png")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	raw := loadRaw(t, fixtureAlpha, domain.FileDir)
	irBytes, err := Normalize(raw, IDs{ModelID: "model-alpha", RevisionID: "rev-alpha"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	dec := formats.DecodeResult{
		Capabilities: raw.Capabilities,
		Resources: []formats.Resource{
			{
				ID: "texture", Kind: formats.ResourceKindTexture, MediaType: "image/png",
				SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), AbsPath: path,
			},
			{
				ID: "model", Kind: formats.ResourceKindModel, MediaType: "application/json",
				SizeBytes: 2, SHA256: "00", AbsPath: filepath.Join(dir, "model.json"),
			},
		},
	}
	bundle, err := BundleFromDecode(dec, irBytes)
	if err != nil {
		t.Fatalf("BundleFromDecode error = %v", err)
	}
	if len(bundle.Resources) != 1 {
		t.Fatalf("resources = %+v, want only the texture", bundle.Resources)
	}
	root := t.TempDir()
	p := NewPublisher(PublisherConfig{Root: root})
	tx := newFixtureTx(7)
	if err := p.Publish(context.Background(), tx, "rev-alpha", 7, bundle); err != nil {
		t.Fatalf("Publish error = %v", err)
	}
	if len(tx.arts.created) != 2 {
		t.Fatalf("artifacts = %+v, want ir + texture", tx.arts.created)
	}
	for _, art := range tx.arts.created {
		if art.Kind == "texture" {
			staged, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(art.RelPath)))
			if err != nil {
				t.Fatalf("staged texture missing: %v", err)
			}
			if !bytes.Equal(staged, body) {
				t.Fatal("staged texture bytes differ from the source")
			}
		}
	}
}
