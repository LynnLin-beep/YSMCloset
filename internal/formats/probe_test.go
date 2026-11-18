package formats

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func probeDir(t *testing.T, dir string) FormatMatch {
	t.Helper()
	m, err := NewRegistry().Probe(context.Background(), NewDirSource(dir))
	if err != nil {
		t.Fatalf("Probe(dir %s) error = %v", dir, err)
	}
	return m
}

func TestProbePlainDirSyntheticFixture(t *testing.T) {
	m := probeDir(t, fixtureAlpha)
	if m.Family != FamilyPlainDir {
		t.Fatalf("Family = %q, want %q", m.Family, FamilyPlainDir)
	}
	if m.Version != "1.12.0" {
		t.Fatalf("Version = %q, want %q", m.Version, "1.12.0")
	}
	if m.Confidence < 0.7 {
		t.Fatalf("Confidence = %v, want >= 0.7", m.Confidence)
	}
	if !hasEvidence(m, "geometry_file") {
		t.Fatalf("evidence = %v, want a geometry_file entry", m.Evidence)
	}
}

func TestProbePlainZipMatchesplainDir(t *testing.T) {
	src := NewFileSource(fixtureZip(t))
	m, err := NewRegistry().Probe(context.Background(), src)
	if err != nil {
		t.Fatalf("Probe(zip) error = %v", err)
	}
	if m.Family != FamilyPlainZip {
		t.Fatalf("Family = %q, want %q", m.Family, FamilyPlainZip)
	}
	if m.Version != "1.12.0" {
		t.Fatalf("Version = %q, want %q", m.Version, "1.12.0")
	}
	if !hasEvidence(m, "zip_magic") {
		t.Fatalf("evidence = %v, want zip_magic", m.Evidence)
	}
}

// 结构决定家族，扩展名只作线索：把目录内容打包成 .ysm 后缀的 ZIP 仍按结构判定。
func TestProbeUsesStructureNotExtension(t *testing.T) {
	geom := readFile(t, filepath.Join(fixtureAlpha, "geometry.json"))
	zipPath := makeZip(t, []zipEntry{{name: "geometry.json", body: geom}})
	renamed := filepath.Join(t.TempDir(), "model.ysm")
	if err := os.Rename(zipPath, renamed); err != nil {
		t.Fatal(err)
	}
	m, err := NewRegistry().Probe(context.Background(), NewFileSource(renamed))
	if err != nil {
		t.Fatalf("Probe error = %v", err)
	}
	if m.Family != FamilyPlainZip {
		t.Fatalf("Family = %q, want plain_zip by structure", m.Family)
	}
	if !hasEvidence(m, "extension_hint") {
		t.Fatalf("evidence = %v, want extension_hint recorded as a clue only", m.Evidence)
	}
}

func TestProbeModernManifest(t *testing.T) {
	dir := t.TempDir()
	manifest := `{"format_version":"16.2","model":"main","textures":[{"id":"body","path":"textures/body.png"}],"extra_animation":[{"name":"挥手","animation":"wave"}]}`
	if err := os.MkdirAll(filepath.Join(dir, "textures"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	m := probeDir(t, dir)
	if m.Family != FamilyPlainDir {
		t.Fatalf("Family = %q, want plain_dir", m.Family)
	}
	if m.Version != "16.2" {
		t.Fatalf("Version = %q, want 16.2", m.Version)
	}
	if !hasEvidence(m, "manifest_file") {
		t.Fatalf("evidence = %v, want manifest_file", m.Evidence)
	}
}

// 未知的新版本：登记 unknown，不当作损坏（设计稿 §5.1 第 3 条）。
func TestProbeYSMUnknownVersionIsNotCorruption(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "future.ysm")
	if err := os.WriteFile(p, append([]byte("YSM9\x00"), []byte("whatever")...), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewRegistry().Probe(context.Background(), NewFileSource(p))
	if err != nil {
		t.Fatalf("Probe(future ysm) error = %v, want nil (unknown != corrupt)", err)
	}
	if m.Family != FamilyYSM {
		t.Fatalf("Family = %q, want ysm", m.Family)
	}
	if m.Version != "" {
		t.Fatalf("Version = %q, want empty (unknown)", m.Version)
	}
	if m.VersionBucket != VersionBucketUnknown {
		t.Fatalf("VersionBucket = %q, want %q", m.VersionBucket, VersionBucketUnknown)
	}
	if m.Confidence <= 0 {
		t.Fatalf("Confidence = %v, want > 0 (recognised container, unknown version)", m.Confidence)
	}
}

func TestProbeYSMMagicKnownVersion(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v3.ysm")
	if err := os.WriteFile(p, append([]byte("YSM3\x00"), []byte("x")...), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewRegistry().Probe(context.Background(), NewFileSource(p))
	if err != nil {
		t.Fatalf("Probe error = %v", err)
	}
	if m.Family != FamilyYSM || m.Version != "3" {
		t.Fatalf("match = %+v, want family ysm version 3", m)
	}
	if m.VersionBucket != "<4" {
		t.Fatalf("VersionBucket = %q, want <4", m.VersionBucket)
	}
	if !hasEvidence(m, "ysm_magic") {
		t.Fatalf("evidence = %v, want ysm_magic", m.Evidence)
	}
}

func TestProbeUnknownInputs(t *testing.T) {
	cases := map[string]struct {
		dir  string
		file []byte
	}{
		"empty dir":         {},
		"random bytes":      {file: []byte("\x00\x01\x02 not a container")},
		"text with zip ext": {file: []byte("just text, not a zip")},
	}
	for name, tc := range cases {
		var src BoundedSource
		if tc.file == nil {
			src = NewDirSource(t.TempDir())
		} else {
			p := filepath.Join(t.TempDir(), "x.zip")
			if err := os.WriteFile(p, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			src = NewFileSource(p)
		}
		m, err := NewRegistry().Probe(context.Background(), src)
		if err != nil {
			t.Fatalf("%s: Probe error = %v, want nil (unknown is not an error)", name, err)
		}
		if m.Family != FamilyUnknown {
			t.Fatalf("%s: Family = %q, want unknown", name, m.Family)
		}
	}
}

func TestRegistryProbeIsIndependentOfDecodeGate(t *testing.T) {
	r := NewRegistry(WithDecodeAllowed(func() (bool, string) { return false, "no sandbox" }))
	if _, err := r.Probe(context.Background(), NewDirSource(fixtureAlpha)); err != nil {
		t.Fatalf("Probe with decode disabled error = %v, want nil (probe stays available)", err)
	}
}

func hasEvidence(m FormatMatch, code string) bool {
	for _, e := range m.Evidence {
		if e.Code == code {
			return true
		}
	}
	return false
}
