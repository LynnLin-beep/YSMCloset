package formats

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// writeTree 在临时目录里落一组文件。
func writeTree(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// pngBytes 生成 w×h 的 PNG。
func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: 0x11, G: 0x22, B: 0x33, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func loadModel(t *testing.T, dir string, lim Limits) *RawModel {
	t.Helper()
	m, err := LoadModel(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, lim)
	if err != nil {
		t.Fatalf("LoadModel(%s) error = %v", dir, err)
	}
	return m
}

func findDiag(m *RawModel, code string) (domain.Diagnostic, bool) {
	for _, d := range m.Diagnostics {
		if d.Code == code {
			return d, true
		}
	}
	return domain.Diagnostic{}, false
}

func TestLoadModelSyntheticFixture(t *testing.T) {
	m := loadModel(t, fixtureAlpha, DefaultLimits())

	if m.Match.Family != FamilyPlainDir {
		t.Fatalf("family = %q, want plain_dir", m.Match.Family)
	}
	if m.TextureWidth != 64 || m.TextureHeight != 64 {
		t.Fatalf("texture size = %dx%d, want 64x64", m.TextureWidth, m.TextureHeight)
	}
	if len(m.Bones) != 2 {
		t.Fatalf("bones = %d, want 2", len(m.Bones))
	}
	root, arm := m.Bones[0], m.Bones[1]
	if root.ID != "root" || root.Parent != "" {
		t.Fatalf("bone[0] = %+v, want root without parent", root)
	}
	if arm.ID != "arm" || arm.Parent != "root" {
		t.Fatalf("bone[1] = %+v, want arm parent root", arm)
	}
	if arm.Pivot != (Vec3{2, 10, 0}) {
		t.Fatalf("arm pivot = %v, want [2 10 0]", arm.Pivot)
	}
	if len(m.Cubes) != 1 {
		t.Fatalf("cubes = %d, want 1", len(m.Cubes))
	}
	cube := m.Cubes[0]
	if cube.BoneID != "arm" || cube.Origin != (Vec3{-4, 8, -2}) || cube.Size != (Vec3{8, 8, 4}) {
		t.Fatalf("cube = %+v, want arm origin [-4 8 -2] size [8 8 4]", cube)
	}
	if cube.UV != (Vec2{0, 0}) {
		t.Fatalf("cube uv = %v, want [0 0]", cube.UV)
	}
	if len(m.Textures) != 1 {
		t.Fatalf("textures = %d, want 1", len(m.Textures))
	}
	tex := m.Textures[0]
	// 合成样本的贴图是 8x8 不透明 PNG（左半青、右半洋红）：
	// 1x1 全透明贴图配合 cutout 材质会让整个网格被 alphaTest 丢弃，浏览器验收里 n	// 会渲染成"什么都没有"，所以样本必须有可见像素。
	if tex.MediaType != "image/png" || tex.Width != 8 || tex.Height != 8 {
		t.Fatalf("texture = %+v, want image/png 8x8", tex)
	}
	if tex.SHA256 == "" || tex.SizeBytes == 0 {
		t.Fatalf("texture digest/size not computed: %+v", tex)
	}
	if len(m.Animations) != 1 {
		t.Fatalf("animations = %d, want 1", len(m.Animations))
	}
	clip := m.Animations[0]
	if clip.ID != "animation.ymm_synthetic_alpha.idle" {
		t.Fatalf("clip id = %q", clip.ID)
	}
	if clip.LengthSec != 2.0 || clip.Loop != LoopLoop {
		t.Fatalf("clip = {len %v loop %q}, want {2 loop}", clip.LengthSec, clip.Loop)
	}
	if len(clip.Tracks) != 1 || clip.Tracks[0].BoneID != "arm" {
		t.Fatalf("tracks = %+v, want single arm track", clip.Tracks)
	}
	if got := len(clip.Tracks[0].Rotation); got != 3 {
		t.Fatalf("rotation keys = %d, want 3", got)
	}
	if clip.Tracks[0].Rotation[1].V != (Vec3{0, 45, 0}) {
		t.Fatalf("rotation key[1] = %v, want degrees [0 45 0]", clip.Tracks[0].Rotation[1].V)
	}

	wantCaps := domain.CapabilitySet{
		Indexed: domain.CapabilityOK,
		Static:  domain.CapabilityOK,
		Wheel:   domain.CapabilityUnavailable,
	}
	if m.Capabilities != wantCaps {
		t.Fatalf("capabilities = %+v, want %+v", m.Capabilities, wantCaps)
	}
}

func TestLoadModelZipMatchesDir(t *testing.T) {
	dirModel := loadModel(t, fixtureAlpha, DefaultLimits())
	zipModel, err := LoadModel(context.Background(), SourceSnapshot{Path: fixtureZip(t), Kind: domain.FileZip}, DefaultLimits())
	if err != nil {
		t.Fatalf("LoadModel(zip) error = %v", err)
	}
	if zipModel.Match.Family != FamilyPlainZip {
		t.Fatalf("zip family = %q, want plain_zip", zipModel.Match.Family)
	}
	// 除 family 外，结构必须一致。
	dirModel.Match = FormatMatch{}
	zipModel.Match = FormatMatch{}
	if !rawModelsEqual(t, dirModel, zipModel) {
		t.Fatalf("zip model differs from dir model:\ndir=%+v\nzip=%+v", dirModel, zipModel)
	}
}

func rawModelsEqual(t *testing.T, a, b *RawModel) bool {
	t.Helper()
	ja, err := EncodeLine(a)
	if err != nil {
		t.Fatal(err)
	}
	jb, err := EncodeLine(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(ja) == string(jb)
}

// 破损动画：静态预览仍可用，轮盘降级为 partial 并给出诊断码（不崩溃）。
func TestLoadModelBrokenAnimationKeepsStatic(t *testing.T) {
	files := map[string][]byte{
		"geometry.json": []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"identifier":"geometry.broken","texture_width":64,"texture_height":64},"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[8,8,8],"uv":[0,0]}]}]}]}`),
		"texture.png":   pngBytes(t, 8, 8),
		// 关键帧值只有两个分量：必须被判为破损，而不是让整次解码失败。
		"animation.json":       []byte(`{"format_version":"1.8.0","animations":{"anim.broken":{"animation_length":1,"loop":true,"bones":{"root":{"rotation":{"0.0":[0,0],"1.0":[0,0,0]}}}}}}`),
		"extra_animation.json": []byte(`{"extra_animations":[{"name":"挥手","animation":"anim.broken"}]}`),
	}
	m := loadModel(t, writeTree(t, files), DefaultLimits())

	if m.Capabilities.Static != domain.CapabilityOK {
		t.Fatalf("static = %q, want ok", m.Capabilities.Static)
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial", m.Capabilities.Wheel)
	}
	diag, ok := findDiag(m, CodeBrokenAnimation)
	if !ok {
		t.Fatalf("diagnostics = %+v, want %s", m.Diagnostics, CodeBrokenAnimation)
	}
	if diag.ScopeID != "clip:anim.broken" {
		t.Fatalf("diagnostic scope = %q, want clip:anim.broken", diag.ScopeID)
	}
	if len(m.Animations) != 0 {
		t.Fatalf("animations = %d, want the broken clip dropped", len(m.Animations))
	}
}

func TestLoadModelRouletteMenu(t *testing.T) {
	files := map[string][]byte{
		"geometry.json":        []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":32,"texture_height":32},"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[4,4,4],"uv":[0,0]}]}]}]}`),
		"texture.png":          pngBytes(t, 4, 4),
		"animation.json":       []byte(`{"format_version":"1.8.0","animations":{"wave":{"animation_length":1.5,"loop":true,"bones":{"root":{"position":{"0.0":[0,0,0],"1.0":[0,1,0]}}}}}}`),
		"extra_animation.json": []byte(`{"extra_animations":[{"name":"挥手","animation":"wave"},{"name":"缺失","animation":"nope"}]}`),
	}
	m := loadModel(t, writeTree(t, files), DefaultLimits())

	if len(m.Menus) != 1 {
		t.Fatalf("menus = %d, want 1 root menu", len(m.Menus))
	}
	menu := m.Menus[0]
	if len(menu.Items) != 2 {
		t.Fatalf("menu items = %d, want 2 in source order", len(menu.Items))
	}
	if menu.Items[0].Action.Kind != "play" || menu.Items[0].Action.ClipID != "wave" {
		t.Fatalf("item[0] = %+v, want play wave", menu.Items[0])
	}
	if menu.Items[1].Action.Kind != "unsupported" || menu.Items[1].Action.Reason != CodeMissingClip {
		t.Fatalf("item[1] = %+v, want unsupported %s", menu.Items[1], CodeMissingClip)
	}
	if m.Capabilities.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel = %q, want partial (one slot disabled)", m.Capabilities.Wheel)
	}
}

func TestLoadModelRouletteAllResolvableIsOK(t *testing.T) {
	files := map[string][]byte{
		"geometry.json":        []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":16,"texture_height":16},"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[2,2,2],"uv":[0,0]}]}]}]}`),
		"texture.png":          pngBytes(t, 2, 2),
		"animation.json":       []byte(`{"format_version":"1.8.0","animations":{"wave":{"animation_length":1,"loop":false,"bones":{"root":{"rotation":{"0.0":[0,0,0]}}}}}}`),
		"extra_animation.json": []byte(`{"extra_animations":[{"name":"挥手","animation":"wave"}]}`),
	}
	m := loadModel(t, writeTree(t, files), DefaultLimits())
	if m.Capabilities.Wheel != domain.CapabilityOK {
		t.Fatalf("wheel = %q, want ok: %+v", m.Capabilities.Wheel, m.Diagnostics)
	}
	if len(m.Animations) != 1 || m.Animations[0].Loop != LoopOnce {
		t.Fatalf("animations = %+v, want single clip with loop=once", m.Animations)
	}
}

func TestLoadModelTextureTooLargeIsDiagnosed(t *testing.T) {
	files := map[string][]byte{
		"geometry.json": []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":16,"texture_height":16},"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[2,2,2],"uv":[0,0]}]}]}]}`),
		"texture.png":   pngBytes(t, 8, 8),
	}
	lim := DefaultLimits()
	lim.MaxTextureEdge = 4
	m := loadModel(t, writeTree(t, files), lim)
	if _, ok := findDiag(m, CodeTextureTooLarge); !ok {
		t.Fatalf("diagnostics = %+v, want %s", m.Diagnostics, CodeTextureTooLarge)
	}
	if len(m.Textures) != 0 {
		t.Fatalf("textures = %d, want 0 (oversized texture rejected)", len(m.Textures))
	}
	if m.Capabilities.Static != domain.CapabilityPartial {
		t.Fatalf("static = %q, want partial without usable texture", m.Capabilities.Static)
	}
}

func TestLoadModelUnsupportedTextureTypeIsDiagnosed(t *testing.T) {
	files := map[string][]byte{
		"geometry.json": []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":16,"texture_height":16},"bones":[{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[2,2,2],"uv":[0,0]}]}]}]}`),
		"texture.webp":  []byte("RIFF....WEBP"),
		"texture.png":   pngBytes(t, 2, 2),
	}
	m := loadModel(t, writeTree(t, files), DefaultLimits())
	if _, ok := findDiag(m, CodeTextureType); !ok {
		t.Fatalf("diagnostics = %+v, want %s", m.Diagnostics, CodeTextureType)
	}
	if len(m.Textures) != 1 || m.Textures[0].MediaType != "image/png" {
		t.Fatalf("textures = %+v, want only the png", m.Textures)
	}
}

func TestLoadModelBoneLimit(t *testing.T) {
	files := map[string][]byte{
		"geometry.json": []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":16,"texture_height":16},"bones":[
			{"name":"a","pivot":[0,0,0]},{"name":"b","parent":"a","pivot":[1,0,0]},{"name":"c","parent":"b","pivot":[2,0,0]}]}]}`),
	}
	lim := DefaultLimits()
	lim.MaxBones = 2
	_, err := LoadModel(context.Background(), SourceSnapshot{Path: writeTree(t, files), Kind: domain.FileDir}, lim)
	if err == nil {
		t.Fatal("LoadModel over bone limit = nil error, want BONE_LIMIT")
	}
	if !errors.Is(err, ErrQuota) || ErrorCode(err) != CodeBoneLimit {
		t.Fatalf("error = %v, want quota %s", err, CodeBoneLimit)
	}
}

func TestLoadModelCorruptGeometry(t *testing.T) {
	files := map[string][]byte{"geometry.json": []byte(`{"format_version": `)}
	_, err := LoadModel(context.Background(), SourceSnapshot{Path: writeTree(t, files), Kind: domain.FileDir}, DefaultLimits())
	if err == nil {
		t.Fatal("LoadModel(corrupt geometry) = nil error, want INVALID_JSON")
	}
	if ErrorCode(err) != CodeInvalidJSON {
		t.Fatalf("error = %v, want %s", err, CodeInvalidJSON)
	}
}

func TestLoadModelWithoutGeometryIsUnsupported(t *testing.T) {
	files := map[string][]byte{"texture.png": pngBytes(t, 2, 2)}
	_, err := LoadModel(context.Background(), SourceSnapshot{Path: writeTree(t, files), Kind: domain.FileDir}, DefaultLimits())
	if err == nil {
		t.Fatal("LoadModel(no geometry) = nil error, want unsupported")
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("error = %v, want unsupported", err)
	}
}

// .ysm 魔数容器在 M0/M1 只索引：解码必须显式拒绝而不是静默产出半成品。
func TestLoadModelYSMIsIndexOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v2.ysm")
	if err := os.WriteFile(p, append([]byte("YSM2\x00"), []byte("payload")...), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadModel(context.Background(), SourceSnapshot{Path: p, Kind: domain.FileYSM}, DefaultLimits())
	if err == nil {
		t.Fatal("LoadModel(ysm) = nil error, want unsupported (index-only)")
	}
	if ErrorCode(err) != CodeYSMDecodeUnsupported {
		t.Fatalf("error = %v, want %s", err, CodeYSMDecodeUnsupported)
	}
}

// 重复骨骼名不得产出重复骨骼（否则 IR 拓扑校验必拒）；只保留第一次出现。
func TestLoadModelDuplicateBoneNames(t *testing.T) {
	files := map[string][]byte{
		"geometry.json": []byte(`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":16,"texture_height":16},"bones":[
			{"name":"root","pivot":[0,0,0],"cubes":[{"origin":[0,0,0],"size":[2,2,2],"uv":[0,0]}]},
			{"name":"root","parent":"ghost","pivot":[1,0,0],"cubes":[{"origin":[0,0,0],"size":[1,1,1],"uv":[0,0]}]}]}]}`),
		"texture.png": pngBytes(t, 2, 2),
	}
	m := loadModel(t, writeTree(t, files), DefaultLimits())
	if len(m.Bones) != 1 {
		t.Fatalf("bones = %+v, want exactly one (duplicate name ignored)", m.Bones)
	}
	if m.Bones[0].ID != "root" || m.Bones[0].Parent != "" {
		t.Fatalf("bone = %+v, want root without parent", m.Bones[0])
	}
	if len(m.Cubes) != 1 {
		t.Fatalf("cubes = %d, want 1 (duplicate bone's cubes ignored)", len(m.Cubes))
	}
	var sawDiag bool
	for _, d := range m.Diagnostics {
		if d.Code == CodeDuplicateBone {
			sawDiag = true
		}
	}
	if !sawDiag {
		t.Fatalf("diagnostics = %+v, want %s", m.Diagnostics, CodeDuplicateBone)
	}
}
