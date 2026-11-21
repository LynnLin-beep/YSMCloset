package formats

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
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
