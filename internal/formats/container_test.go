package formats

import (
	"archive/zip"
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const fixtureAlpha = "../../fixtures/synthetic/plain-dir/alpha"

type zipEntry struct {
	name string
	body []byte
	mode os.FileMode
}

// makeZip 在临时目录里现场生成归档；仓库不放二进制（fixtures/synthetic/README.md）。
func makeZip(t *testing.T, entries []zipEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "model.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatalf("zip header %q: %v", e.name, err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatalf("zip write %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
	return p
}

func fixtureZip(t *testing.T) string {
	t.Helper()
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	anim := readFile(t, path.Join(fixtureAlpha, "animation.json"))
	tex := readFile(t, path.Join(fixtureAlpha, "texture.png"))
	return makeZip(t, []zipEntry{
		{name: "geometry.json", body: geom},
		{name: "animation.json", body: anim},
		{name: "texture.png", body: tex},
	})
}

func readFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func entryPaths(c Container) []string {
	var out []string
	for _, e := range c.Entries() {
		out = append(out, e.RelPath)
	}
	sort.Strings(out)
	return out
}

func TestOpenDirContainerListsFixture(t *testing.T) {
	c, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: fixtureAlpha, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("OpenSnapshot(dir) error = %v", err)
	}
	defer c.Close()
	if got := c.Root(); got != "" {
		t.Fatalf("Root() = %q, want empty (model files at snapshot root)", got)
	}
	got := entryPaths(c)
	want := []string{"animation.json", "geometry.json", "texture.png"}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entries = %v, want %v", got, want)
		}
	}
}

func TestOpenZipContainerSharesEntriesWithDir(t *testing.T) {
	dirC, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: fixtureAlpha, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("open dir: %v", err)
	}
	defer dirC.Close()
	zipC, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: fixtureZip(t), Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zipC.Close()

	d, z := entryPaths(dirC), entryPaths(zipC)
	if len(d) != len(z) {
		t.Fatalf("dir entries %v != zip entries %v", d, z)
	}
	for i := range d {
		if d[i] != z[i] {
			t.Fatalf("dir entries %v != zip entries %v", d, z)
		}
	}
	// 同一份内容的读取结果必须一致。
	for _, rel := range d {
		db, err := dirC.Read(context.Background(), rel, 1<<20)
		if err != nil {
			t.Fatalf("dir read %s: %v", rel, err)
		}
		zb, err := zipC.Read(context.Background(), rel, 1<<20)
		if err != nil {
			t.Fatalf("zip read %s: %v", rel, err)
		}
		if string(db) != string(zb) {
			t.Fatalf("content mismatch for %s", rel)
		}
	}
}

func TestOpenZipDetectsSingleWrapperRoot(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{{name: "usagi/geometry.json", body: geom}})
	c, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("OpenSnapshot(wrapped zip) error = %v", err)
	}
	defer c.Close()
	if c.Root() != "usagi" {
		t.Fatalf("Root() = %q, want %q", c.Root(), "usagi")
	}
	if got := entryPaths(c); len(got) != 1 || got[0] != "geometry.json" {
		t.Fatalf("entries = %v, want [geometry.json]", got)
	}
}

func TestOpenZipRejectsAmbiguousRoot(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{
		{name: "a/geometry.json", body: geom},
		{name: "b/geometry.json", body: geom},
	})
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(two roots) = nil error, want AMBIGUOUS_ROOT")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeAmbiguousRoot {
		t.Fatalf("error = %v, want CodeError code %s", err, CodeAmbiguousRoot)
	}
}

func TestOpenZipRejectsTraversalEntry(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{
		{name: "geometry.json", body: geom},
		{name: "../evil.png", body: []byte("pwn")},
	})
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(../evil) = nil error, want rejection")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeUnsafePath {
		t.Fatalf("error = %v, want CodeError code %s", err, CodeUnsafePath)
	}
}

func TestOpenZipRejectsEntryLimit(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	entries := []zipEntry{{name: "geometry.json", body: geom}}
	for i := 0; i < 10001; i++ {
		entries = append(entries, zipEntry{name: "junk/f" + itoa(i) + ".bin", body: nil})
	}
	p := makeZip(t, entries)
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(10001 entries) = nil error, want ZIP_ENTRY_LIMIT")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeZipEntryLimit || ce.Class != ClassQuota {
		t.Fatalf("error = %v, want quota %s", err, CodeZipEntryLimit)
	}
}

func TestOpenZipRejectsExtractBomb(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{
		{name: "geometry.json", body: geom},
		{name: "bomb.bin", body: make([]byte, 2<<20)},
	})
	lim := DefaultLimits()
	lim.MaxExtractBytes = 1 << 20
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, lim)
	if err == nil {
		t.Fatal("OpenSnapshot(bomb) = nil error, want ZIP_EXTRACT_LIMIT")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeZipExtractLimit || ce.Class != ClassQuota {
		t.Fatalf("error = %v, want quota %s", err, CodeZipExtractLimit)
	}
}

func TestOpenZipRejectsOversizedEntry(t *testing.T) {
	p := makeZip(t, []zipEntry{{name: "geometry.json", body: make([]byte, 4096)}})
	lim := DefaultLimits()
	lim.MaxEntryBytes = 1024
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, lim)
	if err == nil {
		t.Fatal("OpenSnapshot(oversized entry) = nil error, want ZIP_ENTRY_BYTES")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeZipEntryBytes {
		t.Fatalf("error = %v, want %s", err, CodeZipEntryBytes)
	}
}

func TestOpenZipRejectsDepthLimit(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{{name: "a/b/c/d/e/geometry.json", body: geom}})
	lim := DefaultLimits()
	lim.MaxDepth = 2
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, lim)
	if err == nil {
		t.Fatal("OpenSnapshot(deep path) = nil error, want DEPTH_LIMIT")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeDepthLimit {
		t.Fatalf("error = %v, want %s", err, CodeDepthLimit)
	}
}

func TestOpenZipRejectsCaseCollision(t *testing.T) {
	p := makeZip(t, []zipEntry{
		{name: "geometry.json", body: []byte("{}")},
		{name: "textures/Body.png", body: []byte("a")},
		{name: "textures/body.png", body: []byte("b")},
	})
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(case collision) = nil error, want PATH_CASE_COLLISION")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodePathCaseCollision {
		t.Fatalf("error = %v, want %s", err, CodePathCaseCollision)
	}
}

// 嵌套归档只登记不解开（设计稿 §5.3）。
func TestOpenZipSkipsNestedArchives(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{
		{name: "geometry.json", body: geom},
		{name: "inner.zip", body: []byte("PK\x03\x04inner")},
	})
	c, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("OpenSnapshot(nested) error = %v", err)
	}
	defer c.Close()
	for _, rel := range entryPaths(c) {
		if rel == "inner.zip" {
			t.Fatal("nested archive listed as model entry, want skipped")
		}
	}
	if nested := c.Nested(); len(nested) != 1 || nested[0] != "inner.zip" {
		t.Fatalf("Nested() = %v, want [inner.zip]", nested)
	}
}

func TestOpenDirRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "geometry.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "evil.png")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "texture.png")); err != nil {
		t.Skipf("symlink unsupported on this filesystem: %v", err)
	}
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(dir with symlink) = nil error, want rejection")
	}
	var ce *CodeError
	if !errors.As(err, &ce) || ce.Code != CodeSymlinkRejected {
		t.Fatalf("error = %v, want %s", err, CodeSymlinkRejected)
	}
}

func TestContainerReadRejectsUnknownEntry(t *testing.T) {
	c, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: fixtureAlpha, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Read(context.Background(), "nope.png", 1024); err == nil {
		t.Fatal("Read(unknown entry) = nil error, want rejection")
	}
	if _, err := c.Read(context.Background(), "../geometry.json", 1024); err == nil {
		t.Fatal("Read(traversal) = nil error, want rejection")
	}
}

func TestOpenZipExcludesEntriesOutsideDetectedRoot(t *testing.T) {
	geom := readFile(t, path.Join(fixtureAlpha, "geometry.json"))
	p := makeZip(t, []zipEntry{
		{name: "usagi/geometry.json", body: geom},
		{name: "usagi/texture.png", body: []byte("png")},
		{name: "__MACOSX/._texture.png", body: []byte("appledouble")},
		{name: "README.txt", body: []byte("top-level readme")},
	})
	c, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("OpenSnapshot: %v", err)
	}
	defer c.Close()
	if c.Root() != "usagi" {
		t.Fatalf("Root() = %q, want usagi", c.Root())
	}
	entries := c.Entries()
	if len(entries) != 2 {
		t.Fatalf("len(Entries) = %d (%v), want 2 (entries outside root must be excluded)", len(entries), entryPaths(c))
	}
	for _, e := range entries {
		if _, err := c.Read(context.Background(), e.RelPath, 1024*1024); err != nil {
			t.Fatalf("listed entry %q failed to Read: %v", e.RelPath, err)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
