package preview

import (
	"archive/zip"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

const fixtureAlpha = "../../fixtures/synthetic/plain-dir/alpha"

func loadRaw(t *testing.T, path string, kind domain.FileKind) *formats.RawModel {
	t.Helper()
	m, err := formats.LoadModel(context.Background(), formats.SourceSnapshot{Path: path, Kind: kind}, formats.DefaultLimits())
	if err != nil {
		t.Fatalf("LoadModel(%s) error = %v", path, err)
	}
	return m
}

func parseIR(t *testing.T, raw []byte) IR {
	t.Helper()
	var ir IR
	if err := json.Unmarshal(raw, &ir); err != nil {
		t.Fatalf("normalized IR is not valid json: %v\n%s", err, raw)
	}
	return ir
}

func normalize(t *testing.T, m *formats.RawModel) IR {
	t.Helper()
	raw, err := Normalize(m, IDs{ModelID: "model-alpha", RevisionID: "rev-alpha"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	return parseIR(t, raw)
}

// 合成样本的 pivot/UV/角度 golden（fixtures/synthetic/README.md 的期望值）。
func TestNormalizeSyntheticFixture(t *testing.T) {
	ir := normalize(t, loadRaw(t, fixtureAlpha, domain.FileDir))

	if ir.Schema != SchemaVersion {
		t.Fatalf("schema = %q, want %q", ir.Schema, SchemaVersion)
	}
	if ir.ModelID != "model-alpha" || ir.RevisionID != "rev-alpha" {
		t.Fatalf("ids = %q/%q", ir.ModelID, ir.RevisionID)
	}
	if len(ir.Scene.Skeletons) != 2 {
		t.Fatalf("skeletons = %d, want 2", len(ir.Scene.Skeletons))
	}
	arm := ir.Scene.Skeletons[1]
	if arm.ID != "arm" || arm.ParentID == nil || *arm.ParentID != "root" {
		t.Fatalf("arm skeleton = %+v, want parent root", arm)
	}
	// 16 模型单位 = 1 显示单位。
	if !vecEquals(arm.Pivot, [3]float64{0.125, 0.625, 0}) {
		t.Fatalf("arm pivot = %v, want [0.125 0.625 0]", arm.Pivot)
	}

	if len(ir.Scene.Meshes) != 1 {
		t.Fatalf("meshes = %d, want 1 (one cube)", len(ir.Scene.Meshes))
	}
	mesh := ir.Scene.Meshes[0]
	if mesh.SkeletonID != "arm" {
		t.Fatalf("mesh skeleton = %q", mesh.SkeletonID)
	}
	if mesh.MaterialID == nil || *mesh.MaterialID != "material:texture" {
		t.Fatalf("mesh material = %v, want material:texture", mesh.MaterialID)
	}
	if len(mesh.Positions)%3 != 0 || len(mesh.Positions) != 24*3 {
		t.Fatalf("positions = %d values, want 24 vertices × 3", len(mesh.Positions))
	}
	if len(mesh.UVs) != 24*2 {
		t.Fatalf("uvs = %d values, want 24 × 2", len(mesh.UVs))
	}
	if len(mesh.Triangles) != 6*6 {
		t.Fatalf("triangles = %d indices, want 6 faces × 2 tris × 3", len(mesh.Triangles))
	}
	// 立方体 origin[-4,8,-2] size[8,8,4] 相对骨骼 pivot[2,10,0] → 局部 [-6,-2,-2]..[2,6,2]，
	// 除以 16 后为 [-0.375,-0.125,-0.125]..[0.125,0.375,0.125]。
	minV, maxV := bbox(mesh.Positions)
	wantMin := [3]float64{-0.375, -0.125, -0.125}
	wantMax := [3]float64{0.125, 0.375, 0.125}
	if !vecEquals(minV, wantMin) || !vecEquals(maxV, wantMax) {
		t.Fatalf("mesh bbox = %v..%v, want %v..%v", minV, maxV, wantMin, wantMax)
	}

	// UV 起点 [0,0]，尺寸 [8,8,4]，纹理 64×64：盒子 UV 展开宽 = 2·sz + 2·sx = 24px，
	// 高 = sz + sy = 12px → UV 包围盒 [0, 24/64] × [0, 12/64]。
	uvMin, uvMax := vec2Box(mesh.UVs)
	if !nearly(uvMin[0], 0) || !nearly(uvMin[1], 0) {
		t.Fatalf("uv min = %v, want [0 0]", uvMin)
	}
	if !nearly(uvMax[0], 24.0/64.0) || !nearly(uvMax[1], 12.0/64.0) {
		t.Fatalf("uv max = %v, want [0.375 0.1875]", uvMax)
	}

	if len(ir.Scene.Materials) != 1 {
		t.Fatalf("materials = %d, want 1", len(ir.Scene.Materials))
	}
	mat := ir.Scene.Materials[0]
	if mat.ResourceID == nil || *mat.ResourceID != "texture" {
		t.Fatalf("material resource = %v, want texture", mat.ResourceID)
	}
	if mat.AlphaMode != "cutout" {
		t.Fatalf("alphaMode = %q, want cutout", mat.AlphaMode)
	}
	if len(ir.Resources) != 1 || ir.Resources[0].MediaType != "image/png" || ir.Resources[0].Size <= 0 {
		t.Fatalf("resources = %+v, want one png", ir.Resources)
	}

	if len(ir.Clips) != 1 {
		t.Fatalf("clips = %d, want 1", len(ir.Clips))
	}
	clip := ir.Clips[0]
	if clip.ID != "animation.ymm_synthetic_alpha.idle" || clip.Loop != "loop" || !nearly(clip.DurationSec, 2) {
		t.Fatalf("clip = %+v", clip)
	}
	if len(clip.Tracks) != 1 || clip.Tracks[0].BoneID != "arm" {
		t.Fatalf("tracks = %+v", clip.Tracks)
	}
	rot := clip.Tracks[0].Rotation
	if len(rot) != 3 {
		t.Fatalf("rotation keys = %d, want 3", len(rot))
	}
	// 45° → π/4 弧度。
	if !nearly(rot[1].V[1], math.Pi/4) {
		t.Fatalf("rotation key[1] = %v, want [0 π/4 0]", rot[1].V)
	}
	if !nearly(rot[0].T, 0) || !nearly(rot[2].T, 2) {
		t.Fatalf("keyframe times = %v", rot)
	}

	if ir.Roulette != nil {
		t.Fatalf("roulette = %+v, want null (fixture has no wheel menu)", ir.Roulette)
	}
	if len(ir.Warnings) != 0 {
		t.Fatalf("warnings = %+v, want none", ir.Warnings)
	}
}

// 同一份内容的目录与 ZIP 必须产生语义一致的 IR（M2 验收项）。
func TestNormalizeDirAndZipProduceSameIR(t *testing.T) {
	dirModel := loadRaw(t, fixtureAlpha, domain.FileDir)
	zipModel := loadRaw(t, fixtureZipPath(t), domain.FileZip)

	dirIR := normalize(t, dirModel)
	zipIR := normalize(t, zipModel)
	if !jsonEqual(t, dirIR, zipIR) {
		a, _ := json.MarshalIndent(dirIR, "", "  ")
		b, _ := json.MarshalIndent(zipIR, "", "  ")
		t.Fatalf("dir IR and zip IR differ:\n%s\n---\n%s", a, b)
	}
}

// 破损动画：静态仍有网格，轮盘降级为 partial 并带诊断。
func TestNormalizeBrokenAnimationKeepsStaticMesh(t *testing.T) {
	raw := loadRaw(t, fixtureAlpha, domain.FileDir)
	raw.Animations = nil
	raw.Menus = []formats.RawMenu{{
		ID: "menu:root",
		Items: []formats.RawMenuItem{{
			Label:  "破损",
			Action: formats.RawAction{Kind: "unsupported", Reason: formats.CodeBrokenAnimation},
		}},
	}}
	raw.Diagnostics = append(raw.Diagnostics, domain.Diagnostic{
		Code: formats.CodeBrokenAnimation, ScopeID: "clip:broken", Message: "keyframe missing",
	})
	raw.Capabilities = domain.CapabilitySet{
		Indexed: domain.CapabilityOK, Static: domain.CapabilityOK, Wheel: domain.CapabilityPartial,
	}

	rawIR, err := Normalize(raw, IDs{ModelID: "m", RevisionID: "r"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	ir := parseIR(t, rawIR)
	if len(ir.Scene.Meshes) == 0 {
		t.Fatal("static preview lost its meshes")
	}
	if ir.Roulette == nil || len(ir.Roulette.Menus) != 1 {
		t.Fatalf("roulette = %+v, want one menu with a disabled slot", ir.Roulette)
	}
	action := ir.Roulette.Menus[0].Items[0].Action
	if action.Kind != "unsupported" || action.ReasonCode == nil || *action.ReasonCode != formats.CodeBrokenAnimation {
		t.Fatalf("action = %+v, want unsupported/BROKEN_ANIMATION", action)
	}
	var gotWarning bool
	for _, w := range ir.Warnings {
		if w.Code == formats.CodeBrokenAnimation {
			gotWarning = true
		}
	}
	if !gotWarning {
		t.Fatalf("warnings = %+v, want BROKEN_ANIMATION carried through", ir.Warnings)
	}
	// 降级信息不能丢：IR 必须仍能通过校验。
	if _, err := NewValidator().Validate(rawIR); err != nil {
		t.Fatalf("normalized IR failed validation: %v", err)
	}
}

// 归一产物必须通过冻结 schema 与语义校验（自带自检，防止两边漂移）。
func TestNormalizedIRValidates(t *testing.T) {
	raw, err := Normalize(loadRaw(t, fixtureAlpha, domain.FileDir), IDs{ModelID: "model-alpha", RevisionID: "rev-alpha"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	if diags, err := NewValidator().Validate(raw); err != nil {
		t.Fatalf("Validate(normalized) error = %v (diags %+v)", err, diags)
	}
}

// 轮盘菜单与子菜单归一：槽位按源顺序，引用保留。
func TestNormalizeRouletteMenus(t *testing.T) {
	raw := loadRaw(t, fixtureAlpha, domain.FileDir)
	raw.Menus = []formats.RawMenu{
		{
			ID: "menu:root",
			Items: []formats.RawMenuItem{
				{Label: "动作", Action: formats.RawAction{Kind: "submenu", MenuID: "menu:classify.0"}},
				{Label: "挥手", Action: formats.RawAction{Kind: "play", ClipID: "animation.ymm_synthetic_alpha.idle"}},
			},
		},
		{
			ID: "menu:classify.0", Label: "动作",
			Items: []formats.RawMenuItem{
				{Label: "挥手", Action: formats.RawAction{Kind: "play", ClipID: "animation.ymm_synthetic_alpha.idle"}},
				{Label: "返回", Action: formats.RawAction{Kind: "back"}},
			},
		},
	}
	raw.Capabilities.Wheel = domain.CapabilityOK

	ir := normalize(t, raw)
	if ir.Roulette == nil || ir.Roulette.RootID != "menu:root" {
		t.Fatalf("roulette = %+v", ir.Roulette)
	}
	if len(ir.Roulette.Menus) != 2 {
		t.Fatalf("menus = %d, want 2", len(ir.Roulette.Menus))
	}
	sub := ir.Roulette.Menus[0].Items[0].Action
	if sub.Kind != "submenu" || sub.MenuID == nil || *sub.MenuID != "menu:classify.0" {
		t.Fatalf("submenu action = %+v", sub)
	}
	back := ir.Roulette.Menus[1].Items[1].Action
	if back.Kind != "back" {
		t.Fatalf("back action = %+v", back)
	}
}

// 归一结果用 golden 文件锁定（-update 可刷新）。
func TestNormalizeGoldenFile(t *testing.T) {
	raw, err := Normalize(loadRaw(t, fixtureAlpha, domain.FileDir), IDs{ModelID: "model-alpha", RevisionID: "rev-alpha"})
	if err != nil {
		t.Fatalf("Normalize error = %v", err)
	}
	goldenPath := filepath.Join("testdata", "alpha.ir.json")
	var pretty any
	if err := json.Unmarshal(raw, &pretty); err != nil {
		t.Fatal(err)
	}
	formatted, err := json.MarshalIndent(pretty, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	formatted = append(formatted, '\n')
	if *updateGolden {
		if err := os.WriteFile(goldenPath, formatted, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden (run `go test -run TestNormalizeGoldenFile -update`): %v", err)
	}
	if string(want) != string(formatted) {
		t.Fatalf("IR golden drift; rerun with -update and review the diff")
	}
}

func vecEquals(a, b [3]float64) bool {
	return nearly(a[0], b[0]) && nearly(a[1], b[1]) && nearly(a[2], b[2])
}

func nearly(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func bbox(positions []float64) ([3]float64, [3]float64) {
	min := [3]float64{math.Inf(1), math.Inf(1), math.Inf(1)}
	max := [3]float64{math.Inf(-1), math.Inf(-1), math.Inf(-1)}
	for i := 0; i+2 < len(positions); i += 3 {
		for k := 0; k < 3; k++ {
			v := positions[i+k]
			if v < min[k] {
				min[k] = v
			}
			if v > max[k] {
				max[k] = v
			}
		}
	}
	return min, max
}

func vec2Box(uvs []float64) ([2]float64, [2]float64) {
	min := [2]float64{math.Inf(1), math.Inf(1)}
	max := [2]float64{math.Inf(-1), math.Inf(-1)}
	for i := 0; i+1 < len(uvs); i += 2 {
		for k := 0; k < 2; k++ {
			v := uvs[i+k]
			if v < min[k] {
				min[k] = v
			}
			if v > max[k] {
				max[k] = v
			}
		}
	}
	return min, max
}

// jsonEqual 比较语义相等的 JSON（对象键顺序与数组顺序都要一致，用于 golden 对比）。
func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err := json.Marshal(canonical(a))
	if err != nil {
		t.Fatal(err)
	}
	jb, err := json.Marshal(canonical(b))
	if err != nil {
		t.Fatal(err)
	}
	return string(ja) == string(jb)
}

// canonical 把 map 的键排序，消除 map 迭代顺序差异。
func canonical(v any) any {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for _, k := range keys {
			out[k] = canonical(t[k])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = canonical(t[i])
		}
		return out
	}
	return v
}

// fixtureZipPath 用 archive/zip 现场生成与 fixture 同内容的归档。
func fixtureZipPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "alpha.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range []string{"geometry.json", "animation.json", "texture.png"} {
		body, err := os.ReadFile(filepath.Join(fixtureAlpha, name))
		if err != nil {
			t.Fatal(err)
		}
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}
