package formats

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件的样本全部是**代码里构造的合成字节流**：仓库不放 .ysm 二进制，
// 我们也没有真实 `.ysm` 资产。见 docs/compat/format-matrix.md。

// TestProbeYSMHeaderSynthetic 覆盖头部探测的家族/版本/分桶/受保护判定。
func TestProbeYSMHeaderSynthetic(t *testing.T) {
	window := func(head ...[]byte) []byte {
		var out []byte
		for _, p := range head {
			out = append(out, p...)
		}
		return out
	}
	zeros := func(n int) []byte { return make([]byte, n) }

	cases := []struct {
		name          string
		head          []byte
		wantOK        bool
		wantVersion   string
		wantBucket    string
		wantProtected bool
	}{
		{name: "v1 NUL terminated", head: []byte("YSM1\x00payload"), wantOK: true, wantVersion: "1", wantBucket: VersionBucketLT4},
		{name: "v2", head: window([]byte("YSM2\x00"), []byte{0x00, 0x02, 0x03}), wantOK: true, wantVersion: "2", wantBucket: VersionBucketLT4},
		{name: "v3 no payload", head: []byte("YSM3\x00"), wantOK: true, wantVersion: "3", wantBucket: VersionBucketLT4},
		{name: "protected after terminator", head: []byte("YSM3\x00\x01sealed"), wantOK: true, wantVersion: "3", wantBucket: VersionBucketLT4, wantProtected: true},
		{name: "protected right after version", head: []byte("YSM1\x01payload"), wantOK: true, wantVersion: "1", wantBucket: VersionBucketLT4, wantProtected: true},
		{name: "protected deep in window", head: window([]byte("YSM2\x00\x00\x00"), []byte{0x01, 'x'}), wantOK: true, wantVersion: "2", wantBucket: VersionBucketLT4, wantProtected: true},
		{name: "flag on last window byte", head: window([]byte("YSM3\x00"), zeros(10), []byte{0x01}), wantOK: true, wantVersion: "3", wantBucket: VersionBucketLT4, wantProtected: true},
		{name: "flag past window is ignored", head: window([]byte("YSM3\x00"), zeros(11), []byte{0x01}), wantOK: true, wantVersion: "3", wantBucket: VersionBucketLT4},
		{name: "version byte 0", head: []byte("YSM\x00\x00tail"), wantOK: true, wantBucket: VersionBucketUnknown},
		{name: "version byte letter", head: []byte("YSMZ\x00tail"), wantOK: true, wantBucket: VersionBucketUnknown},
		{name: "version byte 9", head: []byte("YSM9\x00tail"), wantOK: true, wantBucket: VersionBucketUnknown},
		{name: "magic only no version", head: []byte("YSM"), wantOK: true, wantBucket: VersionBucketUnknown},
		{name: "magic and version only", head: []byte("YSM2"), wantOK: true, wantVersion: "2", wantBucket: VersionBucketLT4},
		{name: "magic at offset 3", head: []byte("\x00\x00\x00YSM2\x00x"), wantOK: true, wantVersion: "2", wantBucket: VersionBucketLT4},
		{name: "magic at last window offset", head: window(zeros(10), []byte("   "), []byte("YSM3\x00")), wantOK: true, wantVersion: "3", wantBucket: VersionBucketLT4},
		{name: "magic outside window", head: window(zeros(14), []byte("YSM2\x00")), wantOK: false},
		{name: "text containing magic prefix", head: []byte("YSMATH is not a container"), wantOK: false},
		{name: "empty head", head: nil, wantOK: false},
		{name: "short head", head: []byte("YS"), wantOK: false},
		{name: "zip magic", head: []byte("PK\x03\x04rest"), wantOK: false},
	}

	for _, tc := range cases {
		h, ok := ProbeYSMHeader(tc.head)
		if ok != tc.wantOK {
			t.Fatalf("%s: ok = %v, want %v", tc.name, ok, tc.wantOK)
		}
		if !ok {
			continue
		}
		if h.Match.Family != FamilyYSM {
			t.Fatalf("%s: Family = %q, want ysm", tc.name, h.Match.Family)
		}
		if h.Match.Version != tc.wantVersion {
			t.Fatalf("%s: Version = %q, want %q", tc.name, h.Match.Version, tc.wantVersion)
		}
		if h.Match.VersionBucket != tc.wantBucket {
			t.Fatalf("%s: VersionBucket = %q, want %q", tc.name, h.Match.VersionBucket, tc.wantBucket)
		}
		if h.Protected != tc.wantProtected {
			t.Fatalf("%s: Protected = %v, want %v", tc.name, h.Protected, tc.wantProtected)
		}
		if h.Match.Confidence <= 0 {
			t.Fatalf("%s: Confidence = %v, want > 0", tc.name, h.Match.Confidence)
		}
		if !hasEvidence(h.Match, EvidenceYSMMagic) {
			t.Fatalf("%s: evidence = %v, want %s", tc.name, h.Match.Evidence, EvidenceYSMMagic)
		}
		if tc.wantVersion == "" {
			if !hasEvidence(h.Match, EvidenceYSMVersionUnknown) {
				t.Fatalf("%s: evidence = %v, want %s", tc.name, h.Match.Evidence, EvidenceYSMVersionUnknown)
			}
		} else if hasEvidence(h.Match, EvidenceYSMVersionUnknown) {
			t.Fatalf("%s: evidence = %v, unexpected %s", tc.name, h.Match.Evidence, EvidenceYSMVersionUnknown)
		}
		// 本里程碑 `.ysm` 一律仅索引：受保护容器只是把这条上限说得更硬（不解密）。
		assertIndexOnlyCaps(t, tc.name, h.Capabilities)
		if tc.wantProtected {
			if !hasEvidence(h.Match, EvidenceYSMProtected) {
				t.Fatalf("%s: evidence = %v, want %s", tc.name, h.Match.Evidence, EvidenceYSMProtected)
			}
			if !hasDiagnostic(h.Diagnostics, CodeProtectedPackage) {
				t.Fatalf("%s: diagnostics = %v, want %s", tc.name, h.Diagnostics, CodeProtectedPackage)
			}
		} else {
			if hasEvidence(h.Match, EvidenceYSMProtected) {
				t.Fatalf("%s: evidence = %v, unexpected %s", tc.name, h.Match.Evidence, EvidenceYSMProtected)
			}
			if hasDiagnostic(h.Diagnostics, CodeProtectedPackage) {
				t.Fatalf("%s: diagnostics = %v, unexpected %s", tc.name, h.Diagnostics, CodeProtectedPackage)
			}
		}
	}
}

// TestVersionBucketBoundaries 逐个钉住 §5.2 的分桶边界。
func TestVersionBucketBoundaries(t *testing.T) {
	cases := []struct{ version, want string }{
		{"3", VersionBucketLT4},
		{"4", VersionBucket4To15},
		{"15", VersionBucket4To15},
		{"15.9", VersionBucket4To15},
		{"16", VersionBucket16To25},
		{"25", VersionBucket16To25},
		{"25.1", VersionBucket16To25},
		{"26", VersionBucket26To31},
		{"31", VersionBucket26To31},
		{"31.0", VersionBucket26To31},
		{"32", VersionBucketGE32},
		{"100.4", VersionBucketGE32},
		{"", VersionBucketUnknown},
		{"   ", VersionBucketUnknown},
		{"unknown", VersionBucketUnknown},
	}
	for _, tc := range cases {
		if got := versionBucket(tc.version); got != tc.want {
			t.Fatalf("versionBucket(%q) = %q, want %q", tc.version, got, tc.want)
		}
	}
}

// TestProbeYSMContainersSynthetic 用真的走 ProbeSource 的合成文件覆盖
// v1/v2/v3、受保护、未知版本字节、空文件、只有魔数。
func TestProbeYSMContainersSynthetic(t *testing.T) {
	cases := []struct {
		name          string
		body          []byte
		wantFamily    Family
		wantVersion   string
		wantBucket    string
		wantProtected bool
	}{
		{name: "v1.ysm", body: []byte("YSM1\x00payload-v1"), wantFamily: FamilyYSM, wantVersion: "1", wantBucket: VersionBucketLT4},
		{name: "v2.ysm", body: []byte("YSM2\x00payload-v2"), wantFamily: FamilyYSM, wantVersion: "2", wantBucket: VersionBucketLT4},
		{name: "v3.ysm", body: []byte("YSM3\x00payload-v3"), wantFamily: FamilyYSM, wantVersion: "3", wantBucket: VersionBucketLT4},
		{name: "protected.ysm", body: []byte("YSM3\x00\x01sealed"), wantFamily: FamilyYSM, wantVersion: "3", wantBucket: VersionBucketLT4, wantProtected: true},
		{name: "future.ysm", body: []byte("YSM9\x00whatever"), wantFamily: FamilyYSM, wantBucket: VersionBucketUnknown},
		{name: "letter.ysm", body: []byte("YSMZ\x00whatever"), wantFamily: FamilyYSM, wantBucket: VersionBucketUnknown},
		{name: "magic-only.ysm", body: []byte("YSM"), wantFamily: FamilyYSM, wantBucket: VersionBucketUnknown},
		{name: "empty.ysm", body: nil, wantFamily: FamilyUnknown},
	}

	for _, tc := range cases {
		m := probeYSMFile(t, tc.name, tc.body)
		if m.Family != tc.wantFamily {
			t.Fatalf("%s: Family = %q, want %q", tc.name, m.Family, tc.wantFamily)
		}
		if m.Version != tc.wantVersion {
			t.Fatalf("%s: Version = %q, want %q", tc.name, m.Version, tc.wantVersion)
		}
		if m.Family == FamilyYSM {
			if m.VersionBucket != tc.wantBucket {
				t.Fatalf("%s: VersionBucket = %q, want %q", tc.name, m.VersionBucket, tc.wantBucket)
			}
			// 受保护的证据必须能从 Probe 结果看到（能力/诊断由 ProbeYSMHeader 给出）。
			if got := hasEvidence(m, EvidenceYSMProtected); got != tc.wantProtected {
				t.Fatalf("%s: protected evidence = %v, want %v (evidence %v)", tc.name, got, tc.wantProtected, m.Evidence)
			}
		} else if m.VersionBucket != "" {
			t.Fatalf("%s: VersionBucket = %q, want empty for non-ysm", tc.name, m.VersionBucket)
		}
	}
}

// TestProbeYSMZipManifestBuckets 确认 YSM 家族的 Probe 结果在每个桶上都带 VersionBucket：
// 带 YSM 专有清单字段的 ZIP 按 ysm 家族登记，版本来自清单的 format_version。
func TestProbeYSMZipManifestBuckets(t *testing.T) {
	cases := []struct{ version, wantBucket string }{
		{"1.2", VersionBucketLT4},
		{"4.0", VersionBucket4To15},
		{"16.2", VersionBucket16To25},
		{"31", VersionBucket26To31},
		{"32.0", VersionBucketGE32},
	}
	for _, tc := range cases {
		manifest := `{"format_version":"` + tc.version + `","model":"main","extra_animation":[{"name":"挥手","animation":"wave"}]}`
		p := makeZip(t, []zipEntry{{name: "manifest.json", body: []byte(manifest)}})
		m, err := NewRegistry().Probe(context.Background(), NewFileSource(p))
		if err != nil {
			t.Fatalf("Probe(zip %s) error = %v", tc.version, err)
		}
		if m.Family != FamilyYSM {
			t.Fatalf("version %s: Family = %q, want ysm (ysm-specific manifest)", tc.version, m.Family)
		}
		if m.Version != tc.version {
			t.Fatalf("version %s: Version = %q", tc.version, m.Version)
		}
		if m.VersionBucket != tc.wantBucket {
			t.Fatalf("version %s: VersionBucket = %q, want %q", tc.version, m.VersionBucket, tc.wantBucket)
		}
	}

	// 清单声明 YSM 专有字段但没有可确认版本：桶必须是 version_unknown。
	manifest := `{"model":"main","extra_animation":[{"name":"挥手","animation":"wave"}]}`
	p := makeZip(t, []zipEntry{{name: "manifest.json", body: []byte(manifest)}})
	m, err := NewRegistry().Probe(context.Background(), NewFileSource(p))
	if err != nil {
		t.Fatalf("Probe(zip no version) error = %v", err)
	}
	if m.Family != FamilyYSM {
		t.Fatalf("Family = %q, want ysm", m.Family)
	}
	if m.Version != "" || m.VersionBucket != VersionBucketUnknown {
		t.Fatalf("Version = %q bucket = %q, want empty + %q", m.Version, m.VersionBucket, VersionBucketUnknown)
	}
}

// TestProbeYSMMagicStaysIndexOnly 确认受保护的 `.ysm` 在容器打开阶段仍被拒绝（不解密）。
func TestProbeYSMMagicStaysIndexOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sealed.ysm")
	if err := os.WriteFile(p, []byte("YSM3\x00\x01sealed-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := OpenSnapshot(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileYSM}, DefaultLimits())
	if err == nil {
		t.Fatal("OpenSnapshot(protected ysm) = nil error, want unsupported (index-only, no decryption)")
	}
	if ErrorCode(err) != CodeYSMDecodeUnsupported {
		t.Fatalf("error = %v, want %s", err, CodeYSMDecodeUnsupported)
	}
}

func probeYSMFile(t *testing.T, name string, body []byte) FormatMatch {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	m, err := NewRegistry().Probe(context.Background(), NewFileSource(p))
	if err != nil {
		t.Fatalf("Probe(%s) error = %v, want nil (unknown != corrupt)", name, err)
	}
	return m
}

func assertIndexOnlyCaps(t *testing.T, label string, caps domain.CapabilitySet) {
	t.Helper()
	want := domain.CapabilitySet{
		Indexed: domain.CapabilityOK,
		Static:  domain.CapabilityUnavailable,
		Wheel:   domain.CapabilityUnavailable,
	}
	if caps != want {
		t.Fatalf("%s: capabilities = %+v, want %+v", label, caps, want)
	}
}

func hasDiagnostic(diags []domain.Diagnostic, code string) bool {
	for _, d := range diags {
		if d.Code == code {
			return true
		}
	}
	return false
}
