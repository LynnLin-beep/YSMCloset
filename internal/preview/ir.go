package preview

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

// unitsPerDisplayUnit 是模型单位到显示单位的换算：16 模型单位 = 1 显示单位（设计稿 §6）。
const unitsPerDisplayUnit = 16.0

// IDs 标识 IR 归属：由应用层在发布时提供，不来自模型包自身的声明。
type IDs struct {
	ModelID    domain.ModelID
	RevisionID domain.RevisionID
}

// IR 是 ModelIR v1 的结构化表示，字段与 api/preview-ir.schema.json 一一对应。
type IR struct {
	Schema     string        `json:"schema"`
	ModelID    string        `json:"modelId"`
	RevisionID string        `json:"revisionId"`
	Scene      Scene         `json:"scene"`
	Resources  []ResourceRef `json:"resources"`
	Clips      []Clip        `json:"clips"`
	Roulette   *Roulette     `json:"roulette"`
	Warnings   []Warning     `json:"warnings"`
}

// Scene 是骨骼、网格与材质。
type Scene struct {
	Skeletons []Skeleton `json:"skeletons"`
	Meshes    []Mesh     `json:"meshes"`
	Materials []Material `json:"materials"`
}

// Skeleton 是骨骼：父 ID 与 bind pose pivot（显示单位）。
type Skeleton struct {
	ID       string     `json:"id"`
	ParentID *string    `json:"parentId,omitempty"`
	Pivot    [3]float64 `json:"pivot"`
}

// Mesh 是一个立方体部件的三角网格（骨骼局部坐标、显示单位）。
type Mesh struct {
	ID         string    `json:"id"`
	SkeletonID string    `json:"skeletonId"`
	MaterialID *string   `json:"materialId,omitempty"`
	Positions  []float64 `json:"positions"`
	UVs        []float64 `json:"uvs"`
	Triangles  []int     `json:"triangles"`
}

// Material 指到资源与透明模式。
type Material struct {
	ID          string  `json:"id"`
	ResourceID  *string `json:"resourceId,omitempty"`
	AlphaMode   string  `json:"alphaMode"`
	DoubleSided *bool   `json:"doubleSided,omitempty"`
	UVMirrored  *bool   `json:"uvMirrored,omitempty"`
}

// ResourceRef 是 IR 可见的资源索引（不含物理路径）。
type ResourceRef struct {
	ID        string `json:"id"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
}

// Clip 是一段动画。
type Clip struct {
	ID          string         `json:"id"`
	DurationSec float64        `json:"durationSec"`
	Loop        string         `json:"loop"`
	Tracks      []BoneTrack    `json:"tracks"`
	Events      []PreviewEvent `json:"events"`
}

// BoneTrack 是单骨骼的三通道关键帧。
type BoneTrack struct {
	BoneID   string     `json:"boneId"`
	Position []Keyframe `json:"position"`
	Rotation []Keyframe `json:"rotation"`
	Scale    []Keyframe `json:"scale"`
}

// Keyframe 是时间点上的三元值（位置显示单位、旋转弧度）。
type Keyframe struct {
	T     float64    `json:"t"`
	V     [3]float64 `json:"v"`
	Curve *string    `json:"curve,omitempty"`
}

// PreviewEvent 是预览事件；未支持的事件显式标注 reasonCode。
type PreviewEvent struct {
	AtSec      float64 `json:"atSec"`
	Kind       string  `json:"kind"`
	ResourceID *string `json:"resourceId,omitempty"`
	ReasonCode *string `json:"reasonCode,omitempty"`
}

// Roulette 是轮盘菜单树。
type Roulette struct {
	RootID string `json:"rootId"`
	Menus  []Menu `json:"menus"`
}

// Menu 是轮盘的一页。
type Menu struct {
	ID    string     `json:"id"`
	Label *string    `json:"label,omitempty"`
	Items []MenuItem `json:"items"`
}

// MenuItem 是一个槽位。
type MenuItem struct {
	Label  string      `json:"label"`
	Slot   *int        `json:"slot,omitempty"`
	Action WheelAction `json:"action"`
}

// WheelAction 是轮盘动作；字段按 action kind 使用（与 schema 的 oneOf 对应）。
type WheelAction struct {
	Kind       string   `json:"kind"`
	ClipID     *string  `json:"clipId,omitempty"`
	MenuID     *string  `json:"menuId,omitempty"`
	SettingID  *string  `json:"settingId,omitempty"`
	ValueType  *string  `json:"valueType,omitempty"`
	Min        *float64 `json:"min,omitempty"`
	Max        *float64 `json:"max,omitempty"`
	ReasonCode *string  `json:"reasonCode,omitempty"`
}

// Warning 是归一阶段的降级说明（例如破损动画被禁用）。
type Warning struct {
	Code    string  `json:"code"`
	ScopeID *string `json:"scopeId,omitempty"`
	Message *string `json:"message,omitempty"`
}

// Normalize 把格式中立的中间模型归一成 ModelIR v1 JSON。
//
// 归一策略（适配器职责，golden 锁定）：
//   - 长度：模型单位 ÷ 16 得显示单位；源坐标系已是右手系 Y 向上，不再翻轴。
//   - 旋转：源为角度，IR 存弧度。
//   - UV：Bedrock 盒子 UV 展开，按 geometry 的 texture_width/height 归一，原点在左上。
//   - 每个立方体生成一个 24 顶点/36 索引的网格，顶点为骨骼局部坐标（相对骨骼 pivot）。
func Normalize(rm *formats.RawModel, ids IDs) ([]byte, error) {
	if rm == nil {
		return nil, domain.NewValidation(domain.FieldError{Field: "model", Reason: "decode result has no model"})
	}
	if ids.ModelID == "" || ids.RevisionID == "" {
		return nil, domain.NewValidation(domain.FieldError{Field: "ids", Reason: "modelId and revisionId are required"})
	}
	if len(rm.Bones) == 0 {
		return nil, domain.NewValidation(domain.FieldError{Field: "scene.skeletons", Reason: "model has no bones"})
	}

	ir := IR{
		Schema:     SchemaVersion,
		ModelID:    string(ids.ModelID),
		RevisionID: string(ids.RevisionID),
		Clips:      []Clip{},
		Warnings:   []Warning{},
	}

	// 骨骼：原始名 → IR ID（IR 有字符集与长度限制，动画/网格引用走同一映射）。
	boneIDs := make(map[string]string, len(rm.Bones))
	usedBoneIDs := map[string]bool{}
	for _, b := range rm.Bones {
		id := uniqueID(sanitizeIRID(b.ID), usedBoneIDs)
		boneIDs[b.ID] = id
		sk := Skeleton{
			ID:    id,
			Pivot: displayVec3(b.Pivot, formats.Vec3{}),
		}
		if b.Parent != "" {
			if parent, ok := boneIDs[b.Parent]; ok {
				sk.ParentID = &parent
			} else if parent, ok := lookupBoneID(rm.Bones, b.Parent, boneIDs, usedBoneIDs); ok {
				sk.ParentID = &parent
			}
		}
		ir.Scene.Skeletons = append(ir.Scene.Skeletons, sk)
	}

	// 材质与资源（每个纹理一个材质）。
	usedMaterialIDs := map[string]bool{}
	materialForTexture := make(map[string]string, len(rm.Textures))
	mirrored := make(map[string]bool, len(rm.Textures))
	for _, cube := range rm.Cubes {
		if cube.Mirrored && cube.TextureID != "" {
			mirrored[cube.TextureID] = true
		}
	}
	for _, tex := range rm.Textures {
		resID := sanitizeIRID(tex.ID)
		if !schemaIDPattern(resID) {
			resID = "texture"
		}
		ir.Resources = append(ir.Resources, ResourceRef{
			ID:        resID,
			MediaType: tex.MediaType,
			Size:      tex.SizeBytes,
		})
		matID := uniqueID("material:"+resID, usedMaterialIDs)
		materialForTexture[tex.ID] = matID
		res := resID
		mat := Material{ID: matID, ResourceID: &res, AlphaMode: "cutout"}
		if mirrored[tex.ID] {
			flag := true
			mat.UVMirrored = &flag
		}
		ir.Scene.Materials = append(ir.Scene.Materials, mat)
	}

	// 网格：每个立方体一个。
	pivots := make(map[string]formats.Vec3, len(rm.Bones))
	for _, b := range rm.Bones {
		pivots[b.ID] = b.Pivot
	}
	usedMeshIDs := map[string]bool{}
	for _, cube := range rm.Cubes {
		boneID, ok := boneIDs[cube.BoneID]
		if !ok {
			continue
		}
		pivot := pivots[cube.BoneID]
		positions, uvs, triangles := cubeGeometry(cube, pivot, rm.TextureWidth, rm.TextureHeight)
		mesh := Mesh{
			ID:         uniqueID(sanitizeIRID(cube.ID), usedMeshIDs),
			SkeletonID: boneID,
			Positions:  positions,
			UVs:        uvs,
			Triangles:  triangles,
		}
		if matID, ok := materialForTexture[cube.TextureID]; ok {
			mesh.MaterialID = &matID
		}
		ir.Scene.Meshes = append(ir.Scene.Meshes, mesh)
		if cube.Rotation != (formats.Vec3{}) {
			ir.Warnings = append(ir.Warnings, Warning{
				Code:    "CUBE_ROTATION_APPROXIMATED",
				ScopeID: strPtr(mesh.ID),
				Message: strPtr("cube rotation is baked around the cube centre;待真实样本验收"),
			})
		}
	}

	// 动画。
	clipIDs := make(map[string]string, len(rm.Animations))
	usedClipIDs := map[string]bool{}
	for _, anim := range rm.Animations {
		clipID := uniqueID(sanitizeIRID(anim.ID), usedClipIDs)
		clipIDs[anim.ID] = clipID
		clip := Clip{
			ID:          clipID,
			DurationSec: anim.LengthSec,
			Loop:        loopString(anim.Loop),
			Tracks:      []BoneTrack{},
			Events:      []PreviewEvent{},
		}
		for _, track := range anim.Tracks {
			boneID, ok := boneIDs[track.BoneID]
			if !ok {
				continue
			}
			clip.Tracks = append(clip.Tracks, BoneTrack{
				BoneID:   boneID,
				Position: convertKeys(track.Position, func(v formats.Vec3) [3]float64 { return displayVec3(v, formats.Vec3{}) }),
				Rotation: convertKeys(track.Rotation, func(v formats.Vec3) [3]float64 { return radiansVec3(v) }),
				Scale:    convertKeys(track.Scale, identityVec3),
			})
		}
		ir.Clips = append(ir.Clips, clip)
	}

	// 轮盘。
	ir.Roulette = buildRoulette(rm.Menus, clipIDs)

	// 降级说明：诊断转 warning（不改写码，直接透传稳定错误码）。
	for _, d := range rm.Diagnostics {
		ir.Warnings = append(ir.Warnings, Warning{
			Code:    truncateCode(d.Code),
			ScopeID: strPtr(truncate(d.ScopeID, 128)),
			Message: strPtr(truncate(d.Message, 500)),
		})
		if len(ir.Warnings) >= 4096 {
			break
		}
	}

	return json.Marshal(ir)
}

// lookupBoneID 处理"父骨骼定义在子骨骼之后"的情况。
func lookupBoneID(bones []formats.RawBone, rawParent string, assigned map[string]string, used map[string]bool) (string, bool) {
	for _, b := range bones {
		if b.ID != rawParent {
			continue
		}
		if id, ok := assigned[b.ID]; ok {
			return id, true
		}
		id := uniqueID(sanitizeIRID(b.ID), used)
		assigned[b.ID] = id
		return id, true
	}
	return "", false
}

// buildRoulette 把中间菜单映射为 IR 轮盘；无菜单时返回 nil。
func buildRoulette(menus []formats.RawMenu, clipIDs map[string]string) *Roulette {
	if len(menus) == 0 {
		return nil
	}
	usedMenuIDs := map[string]bool{}
	menuIDs := make(map[string]string, len(menus))
	for _, menu := range menus {
		menuIDs[menu.ID] = uniqueID(sanitizeIRID(menu.ID), usedMenuIDs)
	}
	rootID, ok := menuIDs[menus[0].ID]
	if !ok {
		rootID = "menu:root"
	}
	out := &Roulette{RootID: rootID, Menus: make([]Menu, 0, len(menus))}
	for _, menu := range menus {
		irMenu := Menu{ID: menuIDs[menu.ID], Items: make([]MenuItem, 0, len(menu.Items))}
		if menu.Label != "" {
			irMenu.Label = strPtr(truncate(menu.Label, 200))
		}
		for i, item := range menu.Items {
			slot := i
			irItem := MenuItem{
				Label:  nonEmptyLabel(item.Label),
				Slot:   &slot,
				Action: convertAction(item.Action, clipIDs, menuIDs),
			}
			irMenu.Items = append(irMenu.Items, irItem)
		}
		out.Menus = append(out.Menus, irMenu)
	}
	return out
}

// convertAction 把中间动作转成 IR 动作（保留不可解析槽位为 unsupported）。
func convertAction(action formats.RawAction, clipIDs, menuIDs map[string]string) WheelAction {
	switch action.Kind {
	case "play":
		if id, ok := clipIDs[action.ClipID]; ok {
			return WheelAction{Kind: "play", ClipID: strPtr(id)}
		}
		reason := nonEmpty(action.Reason, formats.CodeMissingClip)
		return WheelAction{Kind: "unsupported", ReasonCode: strPtr(truncateCode(reason))}
	case "submenu":
		if id, ok := menuIDs[action.MenuID]; ok {
			return WheelAction{Kind: "submenu", MenuID: strPtr(id)}
		}
		return WheelAction{Kind: "unsupported", ReasonCode: strPtr("MISSING_MENU")}
	case "back":
		return WheelAction{Kind: "back"}
	case "setting":
		out := WheelAction{Kind: "setting", SettingID: strPtr(sanitizeIRID(action.SettingID))}
		if action.ValueType != "" {
			out.ValueType = strPtr(action.ValueType)
		}
		out.Min = action.Min
		out.Max = action.Max
		return out
	case "unsupported":
		return WheelAction{Kind: "unsupported", ReasonCode: strPtr(truncateCode(nonEmpty(action.Reason, "UNSUPPORTED_ACTION")))}
	default:
		return WheelAction{Kind: "unsupported", ReasonCode: strPtr("UNSUPPORTED_ACTION")}
	}
}

func nonEmptyLabel(label string) string {
	if strings.TrimSpace(label) == "" {
		return "unsupported"
	}
	return truncate(label, 200)
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func loopString(loop formats.LoopMode) string {
	switch loop {
	case formats.LoopOnce:
		return "once"
	case formats.LoopHold:
		return "hold"
	default:
		return "loop"
	}
}

func strPtr(s string) *string { return &s }

// truncateCode 收敛到 schema 允许的 1..64 字符。
func truncateCode(code string) string {
	if code == "" {
		return "UNSPECIFIED"
	}
	return truncate(code, 64)
}

// displayVec3 把模型单位换算成显示单位（÷16）。
func displayVec3(v, _ formats.Vec3) [3]float64 {
	return [3]float64{
		round(v[0] / unitsPerDisplayUnit),
		round(v[1] / unitsPerDisplayUnit),
		round(v[2] / unitsPerDisplayUnit),
	}
}

// radiansVec3 把角度转弧度。
func radiansVec3(v formats.Vec3) [3]float64 {
	return [3]float64{
		round(v[0] * math.Pi / 180),
		round(v[1] * math.Pi / 180),
		round(v[2] * math.Pi / 180),
	}
}

func identityVec3(v formats.Vec3) [3]float64 {
	return [3]float64{round(v[0]), round(v[1]), round(v[2])}
}

// round 抹掉浮点噪声，保证 golden 稳定（0.1 微单位精度足够）。
func round(f float64) float64 {
	if !isFinite(f) {
		return 0
	}
	return math.Round(f*1e9) / 1e9
}

func isFinite(f float64) bool { return f == f && !math.IsInf(f, 0) }

// convertKeys 转换关键帧值。
func convertKeys(keys []formats.RawKeyframe, convert func(formats.Vec3) [3]float64) []Keyframe {
	out := make([]Keyframe, 0, len(keys))
	for _, k := range keys {
		kf := Keyframe{T: round(k.T), V: convert(k.V)}
		if k.Curve != "" && k.Curve != "linear" {
			curve := k.Curve
			kf.Curve = &curve
		}
		out = append(out, kf)
	}
	return out
}

// boxFace 描述立方体一个面的角点、UV 与像素矩形。
type boxFace struct {
	corners [4][3]int
	uv      [4][2]float64
	rect    [4]float64 // u, v, w, h（像素）
}

// cubeGeometry 生成一个立方体的 24 顶点网格（骨骼局部坐标、显示单位）。
func cubeGeometry(cube formats.RawCube, bonePivot formats.Vec3, texW, texH int) ([]float64, []float64, []int) {
	inflate := cube.Inflate
	minX := cube.Origin[0] - bonePivot[0] - inflate
	minY := cube.Origin[1] - bonePivot[1] - inflate
	minZ := cube.Origin[2] - bonePivot[2] - inflate
	maxX := cube.Origin[0] + cube.Size[0] - bonePivot[0] + inflate
	maxY := cube.Origin[1] + cube.Size[1] - bonePivot[1] + inflate
	maxZ := cube.Origin[2] + cube.Size[2] - bonePivot[2] + inflate
	bounds := [2][3]float64{
		{minX, minY, minZ},
		{maxX, maxY, maxZ},
	}

	sx, sy, sz := cube.Size[0], cube.Size[1], cube.Size[2]
	u, v := cube.UV[0], cube.UV[1]
	faces := [6]boxFace{
		{ // west (-X)
			corners: [4][3]int{{0, 0, 0}, {0, 0, 1}, {0, 1, 1}, {0, 1, 0}},
			uv:      [4][2]float64{{0, 1}, {1, 1}, {1, 0}, {0, 0}},
			rect:    [4]float64{u, v + sz, sz, sy},
		},
		{ // east (+X)
			corners: [4][3]int{{1, 0, 1}, {1, 0, 0}, {1, 1, 0}, {1, 1, 1}},
			uv:      [4][2]float64{{0, 1}, {1, 1}, {1, 0}, {0, 0}},
			rect:    [4]float64{u + sz + sx, v + sz, sz, sy},
		},
		{ // north (-Z)
			corners: [4][3]int{{1, 0, 0}, {0, 0, 0}, {0, 1, 0}, {1, 1, 0}},
			uv:      [4][2]float64{{0, 1}, {1, 1}, {1, 0}, {0, 0}},
			rect:    [4]float64{u + sz, v + sz, sx, sy},
		},
		{ // south (+Z)
			corners: [4][3]int{{0, 0, 1}, {1, 0, 1}, {1, 1, 1}, {0, 1, 1}},
			uv:      [4][2]float64{{0, 1}, {1, 1}, {1, 0}, {0, 0}},
			rect:    [4]float64{u + sz + sx + sz, v + sz, sx, sy},
		},
		{ // up (+Y)
			corners: [4][3]int{{0, 1, 1}, {1, 1, 1}, {1, 1, 0}, {0, 1, 0}},
			uv:      [4][2]float64{{0, 1}, {1, 1}, {1, 0}, {0, 0}},
			rect:    [4]float64{u + sz, v, sx, sz},
		},
		{ // down (-Y)
			corners: [4][3]int{{0, 0, 0}, {1, 0, 0}, {1, 0, 1}, {0, 0, 1}},
			uv:      [4][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}},
			rect:    [4]float64{u + sz + sx, v, sx, sz},
		},
	}

	center := [3]float64{
		(cube.Origin[0] + cube.Size[0]/2) - bonePivot[0],
		(cube.Origin[1] + cube.Size[1]/2) - bonePivot[1],
		(cube.Origin[2] + cube.Size[2]/2) - bonePivot[2],
	}
	rotated := cube.Rotation != (formats.Vec3{})

	positions := make([]float64, 0, 24*3)
	uvs := make([]float64, 0, 24*2)
	triangles := make([]int, 0, 36)
	tw, th := float64(texW), float64(texH)
	if tw <= 0 || th <= 0 {
		tw, th = 16, 16
	}

	for faceIdx, face := range faces {
		u0 := face.rect[0] / tw
		v0 := face.rect[1] / th
		u1 := (face.rect[0] + face.rect[2]) / tw
		v1 := (face.rect[1] + face.rect[3]) / th
		base := faceIdx * 4
		for i, corner := range face.corners {
			p := [3]float64{
				bounds[corner[0]][0],
				bounds[corner[1]][1],
				bounds[corner[2]][2],
			}
			if rotated {
				p = rotateEulerDegrees(p, center, cube.Rotation)
			}
			positions = append(positions,
				round(p[0]/unitsPerDisplayUnit),
				round(p[1]/unitsPerDisplayUnit),
				round(p[2]/unitsPerDisplayUnit),
			)
			uvs = append(uvs,
				round(u0+face.uv[i][0]*(u1-u0)),
				round(v0+face.uv[i][1]*(v1-v0)),
			)
		}
		triangles = append(triangles, base, base+1, base+2, base, base+2, base+3)
	}
	return positions, uvs, triangles
}

// rotateEulerDegrees 绕给定中心按 XYZ 顺序旋转（源角度制）。
func rotateEulerDegrees(p, center [3]float64, degrees formats.Vec3) [3]float64 {
	rx := degrees[0] * math.Pi / 180
	ry := degrees[1] * math.Pi / 180
	rz := degrees[2] * math.Pi / 180

	x, y, z := p[0]-center[0], p[1]-center[1], p[2]-center[2]
	// X
	y, z = y*math.Cos(rx)-z*math.Sin(rx), y*math.Sin(rx)+z*math.Cos(rx)
	// Y
	x, z = x*math.Cos(ry)+z*math.Sin(ry), -x*math.Sin(ry)+z*math.Cos(ry)
	// Z
	x, y = x*math.Cos(rz)-y*math.Sin(rz), x*math.Sin(rz)+y*math.Cos(rz)
	return [3]float64{x + center[0], y + center[1], z + center[2]}
}

// sanitizeIRID 收敛到 IR 允许的 ID 字符集（^[A-Za-z0-9_.:-]{1,128}$）。
func sanitizeIRID(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '.', r == '-', r == ':':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "unnamed"
	}
	if len(out) > 128 {
		out = out[:128]
	}
	return out
}

func schemaIDPattern(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '.', c == '-', c == ':':
		default:
			return false
		}
	}
	return true
}

// uniqueID 在命名空间内去重（后缀 -2、-3…）。
func uniqueID(id string, used map[string]bool) string {
	if !used[id] {
		used[id] = true
		return id
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", id, i)
		if !used[candidate] {
			used[candidate] = true
			return candidate
		}
	}
}
