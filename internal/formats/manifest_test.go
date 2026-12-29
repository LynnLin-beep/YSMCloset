package formats

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// writeManifestDir 造一个只含清单（与占位几何）的目录样本。
//
// 为什么要占位几何：包根判定要求清单或几何至少有一个；只有清单的样本
// 与真实导出包不同，容易掩盖"根判定选了子目录"这类问题。
func writeManifestDir(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	if manifest != "" {
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
	}
	geom := `{"format_version":"1.12.0","minecraft:geometry":[{"description":{"identifier":"geometry.m"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "geometry.json"), []byte(geom), 0o600); err != nil {
		t.Fatalf("write geometry: %v", err)
	}
	return dir
}

// 清单同时给出 min_engine_version 与 format_version 时，引擎要求取前者：
// min_engine_version 是作者对引擎的最低要求，format_version 只是清单格式版本，
// 用它当引擎要求已经是"退而求其次"（设计稿 §7：两个来源都要，但语义不同）。
func TestReadManifestInfoPrefersMinEngineVersion(t *testing.T) {
	dir := writeManifestDir(t, `{"min_engine_version":"1.7.10","format_version":"2.5.0","model":"main"}`)
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo: %v", err)
	}
	if info.MinEngineVersion != "1.7.10" {
		t.Fatalf("MinEngineVersion=%q want 1.7.10", info.MinEngineVersion)
	}
	if info.FormatVersion != "2.5.0" {
		t.Fatalf("FormatVersion=%q want 2.5.0", info.FormatVersion)
	}
	if got := info.Requirement(); got != "1.7.10" {
		t.Fatalf("Requirement()=%q want 1.7.10", got)
	}
}

// 清单只有 format_version 时退回它：真实导出包大多不给 min_engine_version，
// 不给就等于"没有这项信息"，此时只能用清单格式版本（设计稿 §7 允许的第二个来源）。
func TestReadManifestInfoFallsBackToFormatVersion(t *testing.T) {
	dir := writeManifestDir(t, `{"format_version":"1.2.0","model":"main"}`)
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo: %v", err)
	}
	if got := info.Requirement(); got != "1.2.0" {
		t.Fatalf("Requirement()=%q want 1.2.0", got)
	}
}

// 两者都没有时必须返回空串：备注预填"读不到就留空"，任何猜测都会把错的
// 引擎要求写进备注，用户没法分辨它是作者声明还是本工具编的。
func TestReadManifestInfoReportsNothingWhenSilent(t *testing.T) {
	dir := writeManifestDir(t, `{"model":"main"}`)
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo: %v", err)
	}
	if got := info.Requirement(); got != "" {
		t.Fatalf("Requirement()=%q want empty", got)
	}
}

// 没有清单（老包的纯几何目录）不是错误：清单缺失 = 没有声明。
func TestReadManifestInfoWithoutManifest(t *testing.T) {
	dir := writeManifestDir(t, "")
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo: %v", err)
	}
	if info != (ManifestInfo{}) {
		t.Fatalf("info=%+v want zero", info)
	}
}

// 清单损坏要报错（而不是当成"没有声明"）：调用方据此留空并记日志，
// 静默返回零值会让"清单坏了"永久隐身。
func TestReadManifestInfoRejectsCorruptManifest(t *testing.T) {
	dir := writeManifestDir(t, `{"min_engine_version":`)
	if _, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits()); err == nil {
		t.Fatal("ReadManifestInfo(corrupt) = nil error, want error")
	}
}

// 受保护 `.ysm` 读不到内容：返回错误，调用方留空。绝不尝试解密或猜。
func TestReadManifestInfoProtectedYSMReturnsError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "protected.ysm")
	if err := os.WriteFile(p, []byte("YSM3\x00\x01sealed"), 0o600); err != nil {
		t.Fatalf("write ysm: %v", err)
	}
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileYSM}, DefaultLimits())
	if err == nil {
		t.Fatalf("ReadManifestInfo(protected ysm) = %+v, want error", info)
	}
	if info != (ManifestInfo{}) {
		t.Fatalf("info=%+v want zero on error", info)
	}
}

// zip 归档走同一份解析：预填不能只在目录形态下生效，否则同一模型
// 换个打包方式备注就没了。
func TestReadManifestInfoFromZip(t *testing.T) {
	zipPath := makeZip(t, []zipEntry{
		{name: "manifest.json", body: []byte(`{"min_engine_version":"1.8.0"}`)},
		{name: "geometry.json", body: []byte(`{"format_version":"1.12.0"}`)},
	})
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: zipPath, Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo(zip): %v", err)
	}
	if got := info.Requirement(); got != "1.8.0" {
		t.Fatalf("Requirement()=%q want 1.8.0", got)
	}
}

// probeOf 直接探测一个目录样本（探测路径是"清单解析失败"最先波及的地方）。
func probeOf(t *testing.T, dir string) FormatMatch {
	t.Helper()
	m, err := ProbeSource(context.Background(), NewSnapshotSource(SourceSnapshot{
		Path: dir, Kind: domain.FileDir, Digest: "sha256:fixture",
	}), DefaultLimits())
	if err != nil {
		t.Fatalf("ProbeSource: %v", err)
	}
	return m
}

// Bedrock 导出工具常把 min_engine_version 写成数组 [1,16,0]。
//
// 这是**既有能力的回归点**：把该字段声明成 string 会让整份清单 json.Unmarshal 失败，
// probe 于是降级成 invalid_json + Confidence 0.5 + Version=""，
// 顺带把 format_version / model / YSM 专有字段一起丢掉（"未知新版本"被误报成"清单坏了"）。
func TestProbeToleratesArrayMinEngineVersion(t *testing.T) {
	const base = `"format_version":"1.8.0","model":"main"`
	absent := probeOf(t, writeManifestDir(t, `{`+base+`}`))
	array := probeOf(t, writeManifestDir(t, `{"min_engine_version":[1,16,0],`+base+`}`))

	if got := array.Version; got != "1.8.0" {
		t.Fatalf("数组形态 version=%q want 1.8.0（清单其余字段必须照常解析）", got)
	}
	if array.Confidence != absent.Confidence {
		t.Fatalf("数组形态 confidence=%v want %v（应与字段缺失一致）", array.Confidence, absent.Confidence)
	}
	if hasEvidence(array, CodeInvalidJSON) {
		t.Fatalf("数组形态被判成清单损坏：evidence=%v", array.Evidence)
	}
	if !hasEvidence(array, "manifest_file") {
		t.Fatalf("数组形态丢了 manifest_file 证据：evidence=%v", array.Evidence)
	}
	if array.Family != absent.Family {
		t.Fatalf("数组形态 family=%q want %q", array.Family, absent.Family)
	}
}

// 数组形态的引擎要求要归一成 "1.16.0"（与字符串形态同构），而不是原样丢掉。
func TestReadManifestInfoAcceptsArrayMinEngineVersion(t *testing.T) {
	dir := writeManifestDir(t, `{"min_engine_version":[1,16,0],"format_version":"1.8.0"}`)
	info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	if err != nil {
		t.Fatalf("ReadManifestInfo: %v", err)
	}
	if info.MinEngineVersion != "1.16.0" {
		t.Fatalf("MinEngineVersion=%q want 1.16.0（[1,16,0] 用 . 连接）", info.MinEngineVersion)
	}
	if got := info.Requirement(); got != "1.16.0" {
		t.Fatalf("Requirement()=%q want 1.16.0", got)
	}
	if info.FormatVersion != "1.8.0" {
		t.Fatalf("FormatVersion=%q want 1.8.0（同一份清单里的其它字段不得受牵连）", info.FormatVersion)
	}
}

// 非法形态（对象/布尔/数字）一律返回空串：不猜、不把不可解释的值写进备注，
// 但**不能**因此破坏探测或整份清单的解析。
func TestReadManifestInfoIgnoresIllegalMinEngineVersion(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
	}{
		{"对象", `{"min_engine_version":{"major":1,"minor":16}}`},
		{"布尔", `{"min_engine_version":true}`},
		{"数字", `{"min_engine_version":1.16}`},
		{"数组含非数字", `{"min_engine_version":[1,"beta",0]}`},
		// null 与小数是"能解析但不是整数"的形态：整份清单照常解析，只有引擎要求留空。
		{"数组含 null", `{"min_engine_version":[1,null,0]}`},
		{"数组含小数", `{"min_engine_version":[1.16,0]}`},
	}
	for _, c := range cases {
		dir := writeManifestDir(t, c.manifest)
		info, err := ReadManifestInfo(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
		if err != nil {
			t.Fatalf("%s: ReadManifestInfo: %v（非法字段不该让整份解析失败）", c.name, err)
		}
		if info.MinEngineVersion != "" {
			t.Fatalf("%s: MinEngineVersion=%q want 空串", c.name, info.MinEngineVersion)
		}
		if got := info.Requirement(); got != "" {
			t.Fatalf("%s: Requirement()=%q want 空串（没有可用的引擎要求）", c.name, got)
		}
		// 探测也不能因为该字段被影响。
		if m := probeOf(t, dir); m.Family != FamilyPlainDir || hasEvidence(m, CodeInvalidJSON) {
			t.Fatalf("%s: 探测结果异常 family=%q evidence=%v", c.name, m.Family, m.Evidence)
		}
	}
}

// TestParseEngineVersion 表驱动钉住"读不到就留空"的边界（ADR 0003 §5、设计稿 §7）。
//
// 为什么这些边界必须逐条钉住：数组形态只接受**整数**元素。JSON 的 null 解进非指针
// 标量是无操作，`json.Number` 又接受小数与整数字符串，于是 `[1,null,0]` 会拼出
// "1..0"、`[1.16,0]` 会拼出 "1.16.0"——两个都是"猜出来的版本"，会让人照着错的版本
// 去升降游戏。整数字符串（`[1,"16",0]`）仍然是明确的整数声明，照常接受。
func TestParseEngineVersion(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"字符串", `"1.16.0"`, "1.16.0"},
		{"字符串带空白", `"  1.7.10  "`, "1.7.10"},
		{"整数数组", `[1,16,0]`, "1.16.0"},
		{"整数字符串数组", `[1,"16",0]`, "1.16.0"},
		{"null 元素", `[1,null,0]`, ""},
		{"小数元素", `[1.16,0]`, ""},
		// 负数不是"第几段"：`[-1,0,0]` 曾归一成 "-1.0.0"，等于把作者写错的值当成
		// 合法引擎版本预填进备注（用户会照着它升降游戏）。
		{"负数元素", `[-1,0,0]`, ""},
		{"负数字符串元素", `[1,"-16",0]`, ""},
		// -0 与 0 同义，不该因为符号位被判非法（仍归一成 "0"）。
		{"负零元素", `[-0,0,0]`, "0.0.0"},
		{"非数字字符串元素", `[1,"beta",0]`, ""},
		{"嵌套数组", `[1,[16],0]`, ""},
		{"对象元素", `[1,{"minor":16},0]`, ""},
		{"布尔元素", `[1,true,0]`, ""},
		{"空数组", `[]`, ""},
		{"对象", `{}`, ""},
		{"单数字", `1.16`, ""},
		{"布尔", `true`, ""},
		{"字段缺失", ``, ""},
		{"null", `null`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseEngineVersion(json.RawMessage(c.raw)); got != c.want {
				t.Fatalf("parseEngineVersion(%s) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}
