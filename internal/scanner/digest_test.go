package scanner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDigestFileStable(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.ysm"), "YSM-CONTENT")

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	first, err := digestFile(root, "a.ysm", maxCandidateBytes)
	if err != nil {
		t.Fatalf("digestFile: %v", err)
	}
	second, err := digestFile(root, "a.ysm", maxCandidateBytes)
	if err != nil {
		t.Fatalf("digestFile: %v", err)
	}
	if first != second {
		t.Fatalf("digest not stable: %q != %q", first, second)
	}
	if len(first) != 64 {
		t.Fatalf("digest length = %d, want 64 hex chars", len(first))
	}

	mustWrite(t, filepath.Join(dir, "a.ysm"), "YSM-CONTENT-2")
	third, err := digestFile(root, "a.ysm", maxCandidateBytes)
	if err != nil {
		t.Fatalf("digestFile: %v", err)
	}
	if third == first {
		t.Fatal("digest unchanged after content change")
	}
}

func TestDigestFileSizeLimit(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.ysm"), "0123456789")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	if _, err := digestFile(root, "a.ysm", 4); err == nil {
		t.Fatal("digestFile succeeded above the size limit")
	}
}

func TestDigestEntriesOrderIndependent(t *testing.T) {
	base := []dirEntry{
		{relPath: "pkg/geometry.json", kind: kindFile, size: 12, mtimeNS: 111},
		{relPath: "pkg/textures/a.png", kind: kindFile, size: 34, mtimeNS: 222},
		{relPath: "pkg/textures", kind: kindDir, size: 0, mtimeNS: 333},
		{relPath: "pkg/manifest.json", kind: kindFile, size: 56, mtimeNS: 444},
	}
	want := digestEntries(base)

	shuffled := []dirEntry{base[3], base[1], base[0], base[2]}
	if got := digestEntries(shuffled); got != want {
		t.Fatalf("digest depends on input order: %q != %q", got, want)
	}

	// 输入本身不可被修改。
	if base[0].relPath != "pkg/geometry.json" {
		t.Fatal("digestEntries mutated its input")
	}

	changed := []dirEntry{base[0], base[1], base[2], {relPath: "pkg/manifest.json", kind: kindFile, size: 56, mtimeNS: 445}}
	if got := digestEntries(changed); got == want {
		t.Fatal("digest unchanged after mtime change")
	}

	if digestEntries(nil) != digestEntries([]dirEntry{}) {
		t.Fatal("empty entry sets must hash identically")
	}
}

func TestCanonicalKeyCaseAndNFKC(t *testing.T) {
	same := [][2]string{
		{"MODEL.ysm", "model.ysm"},
		{"Model.A.YSM", "model.a.ysm"},
		{"Ｋｅｌｖｉｎ", "kelvin"},
		{"Straße", "STRASSE"},
	}
	for _, pair := range same {
		if canonicalKey(pair[0]) != canonicalKey(pair[1]) {
			t.Errorf("canonicalKey(%q) = %q, canonicalKey(%q) = %q; want equal",
				pair[0], canonicalKey(pair[0]), pair[1], canonicalKey(pair[1]))
		}
	}
	diff := [][2]string{{"model.ysm", "model.zip"}, {"a", "b"}}
	for _, pair := range diff {
		if canonicalKey(pair[0]) == canonicalKey(pair[1]) {
			t.Errorf("canonicalKey collision for %q and %q", pair[0], pair[1])
		}
	}
}
