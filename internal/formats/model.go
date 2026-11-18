package formats

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	_ "image/jpeg" // 首版纹理白名单：PNG/JPEG（Global Constraints）
	_ "image/png"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 与 IR schema 的数组上限对齐，避免产出永远无法通过校验的中间模型。
const (
	maxCubes     = 4096
	maxMenus     = 256
	maxMenuItems = 64
)

// LoadModel 打开快照容器并解析中间模型。任何路径都会先经过容器层安全校验。
func LoadModel(ctx context.Context, snap SourceSnapshot, lim Limits) (*RawModel, error) {
	lim = lim.WithDefaults()
	c, err := OpenSnapshot(ctx, snap, lim)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	m, err := loadFromContainer(ctx, c, snap, lim)
	if err != nil {
		return nil, err
	}
	// 家族与版本以结构化探测结果为准（与 Probe 保持同一口径）。
	if match, probeErr := ProbeSource(ctx, NewSnapshotSource(snap), lim); probeErr == nil {
		m.Match = match
	}
	return m, nil
}

func loadFromContainer(ctx context.Context, c Container, snap SourceSnapshot, lim Limits) (*RawModel, error) {
	entries := c.Entries()
	m := &RawModel{
		Capabilities: domain.CapabilitySet{
			Indexed: domain.CapabilityOK,
			Static:  domain.CapabilityUnavailable,
			Wheel:   domain.CapabilityUnavailable,
		},
	}
	m.Match = FormatMatch{Family: FamilyPlainZip}
	if snap.Kind == domain.FileDir {
		m.Match.Family = FamilyPlainDir
	}

	for _, nested := range c.Nested() {
		m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
			Code:    CodeNestedArchive,
			ScopeID: "archive:" + nested,
			Message: "nested archive is registered but never extracted",
		})
	}

	// 1) 清单（现代）或几何（旧版）决定包根；容器层已保证包根唯一。
	manifestRel, hasManifest := firstEntry(entries, isManifestFile)
	geomRel, hasGeometry := firstEntry(entries, isGeometryFile)
	if !hasManifest && !hasGeometry {
		return nil, newError(ClassUnsupported, CodeNoModelRoot, "no manifest.json or geometry.*.json found")
	}

	var manifest manifestDoc
	if hasManifest {
		raw, err := c.Read(ctx, manifestRel, lim.MaxEntryBytes)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, newError(ClassCorrupt, CodeInvalidJSON, "manifest.json is empty")
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, newError(ClassCorrupt, CodeInvalidJSON, "manifest.json is not valid json")
		}
	}

	// 2) 纹理（先解析，几何引用需要 ID 集合）。
	textures := loadTextures(ctx, c, entries, manifest, lim, m)

	// 3) 几何与骨骼。
	if hasGeometry {
		if err := loadGeometry(ctx, c, geomRel, textures, lim, m); err != nil {
			return nil, err
		}
	} else {
		return nil, newError(ClassUnsupported, CodeMissingGeometry, "geometry definition is required for static preview")
	}

	// 4) 动画。
	brokenAnims := loadAnimations(ctx, c, entries, lim, m)

	// 5) 轮盘菜单。
	missingClips := loadRoulette(manifest, entries, ctx, c, lim, m)

	// 6) 能力：分别报告 indexed/static/wheel，局部错误不隐藏为成功。
	staticOK := len(m.Bones) > 0 && len(m.Cubes) > 0 && len(m.Textures) > 0
	switch {
	case staticOK:
		m.Capabilities.Static = domain.CapabilityOK
	case len(m.Bones) > 0:
		m.Capabilities.Static = domain.CapabilityPartial
	default:
		m.Capabilities.Static = domain.CapabilityUnavailable
	}
	switch {
	case len(m.Menus) == 0:
		m.Capabilities.Wheel = domain.CapabilityUnavailable
	case brokenAnims || missingClips:
		m.Capabilities.Wheel = domain.CapabilityPartial
	default:
		m.Capabilities.Wheel = domain.CapabilityOK
	}
	m.Capabilities.Indexed = domain.CapabilityOK
	return m, nil
}

// ---------------------------------------------------------------------------
// 纹理
// ---------------------------------------------------------------------------

type manifestTexture struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type manifestDoc struct {
	FormatVersion       string            `json:"format_version"`
	ModelVersion        string            `json:"model_version"`
	Textures            []manifestTexture `json:"textures"`
	ExtraAnimation      []extraAnimation  `json:"extra_animation"`
	ExtraAnimationClass []rouletteGroup   `json:"extra_animation_classify"`
}

// loadTextures 收集 PNG/JPEG 纹素，校验尺寸上限与总像素上限。
func loadTextures(ctx context.Context, c Container, entries []Entry, manifest manifestDoc, lim Limits, m *RawModel) []string {
	type candidate struct {
		id  string
		rel string
	}
	var candidates []candidate
	seen := map[string]bool{}

	for _, mt := range manifest.Textures {
		rel, err := safeRelPath(mt.Path)
		if err != nil {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeUnsafePath,
				ScopeID: "texture:" + sanitizeID(mt.ID),
				Message: "manifest texture path is unsafe and was ignored",
			})
			continue
		}
		if !entryExists(entries, rel) {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeMissingTexture,
				ScopeID: "texture:" + sanitizeID(mt.ID),
				Message: "manifest texture file is missing",
			})
			continue
		}
		if seen[rel] {
			continue
		}
		seen[rel] = true
		candidates = append(candidates, candidate{id: mt.ID, rel: rel})
	}
	if len(candidates) == 0 && len(manifest.Textures) == 0 {
		for _, e := range entries {
			if !isTextureFile(e.RelPath) {
				continue
			}
			candidates = append(candidates, candidate{rel: e.RelPath})
		}
		// 白名单外的图片类型不静默忽略：给出诊断，但不当作错误。
		for _, e := range entries {
			if !isForeignImageFile(e.RelPath) {
				continue
			}
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureType,
				ScopeID: "texture:" + path.Base(e.RelPath),
				Message: "texture type is not in the first-release whitelist (png/jpeg)",
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].rel < candidates[j].rel })

	var (
		ids         []string
		totalPixels int64
		usedIDs     = map[string]int{}
	)
	for _, cand := range candidates {
		mediaType := mediaTypeOf(cand.rel)
		if mediaType == "" {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureType,
				ScopeID: "texture:" + path.Base(cand.rel),
				Message: "texture type is not in the first-release whitelist (png/jpeg)",
			})
			continue
		}
		if len(ids) >= maxCubes {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureLimit,
				ScopeID: "texture:" + path.Base(cand.rel),
				Message: "texture count exceeds the first-release limit",
			})
			break
		}
		data, err := c.Read(ctx, cand.rel, lim.MaxEntryBytes)
		if err != nil {
			m.Diagnostics = append(m.Diagnostics, textureDiag(err, cand.rel))
			continue
		}
		cfg, _, decErr := image.DecodeConfig(bytes.NewReader(data))
		if decErr != nil {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureType,
				ScopeID: "texture:" + path.Base(cand.rel),
				Message: "texture bytes are not a decodable image",
			})
			continue
		}
		if cfg.Width > lim.MaxTextureEdge || cfg.Height > lim.MaxTextureEdge {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureTooLarge,
				ScopeID: "texture:" + path.Base(cand.rel),
				Message: "texture edge exceeds the configured limit",
			})
			continue
		}
		pixels := int64(cfg.Width) * int64(cfg.Height)
		if pixels > lim.MaxTexturePixels || totalPixels+pixels > lim.MaxTexturePixels {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeTextureTooLarge,
				ScopeID: "texture:" + path.Base(cand.rel),
				Message: "texture pixel budget exceeded",
			})
			continue
		}
		totalPixels += pixels

		id := sanitizeID(cand.id)
		if cand.id == "" {
			id = sanitizeID(strings.TrimSuffix(path.Base(cand.rel), path.Ext(cand.rel)))
		}
		if n, ok := usedIDs[id]; ok {
			usedIDs[id] = n + 1
			id = sanitizeID(id + "_" + strconv.Itoa(n+1))
		} else {
			usedIDs[id] = 0
		}
		sum := sha256.Sum256(data)
		m.Textures = append(m.Textures, RawTexture{
			ID:        id,
			RelPath:   cand.rel,
			MediaType: mediaType,
			Width:     cfg.Width,
			Height:    cfg.Height,
			SizeBytes: int64(len(data)),
			SHA256:    hex.EncodeToString(sum[:]),
			Data:      data,
		})
		ids = append(ids, id)
	}
	return ids
}

func textureDiag(err error, rel string) domain.Diagnostic {
	code := CodeTextureType
	if IsQuota(err) {
		code = CodeTextureTooLarge
	}
	return domain.Diagnostic{Code: code, ScopeID: "texture:" + path.Base(rel), Message: "texture rejected"}
}

func entryExists(entries []Entry, rel string) bool {
	for _, e := range entries {
		if e.RelPath == rel {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 几何
// ---------------------------------------------------------------------------

type geometryDescription struct {
	Identifier    string `json:"identifier"`
	TextureWidth  int    `json:"texture_width"`
	TextureHeight int    `json:"texture_height"`
}

type geometryBone struct {
	Name     string         `json:"name"`
	Parent   string         `json:"parent"`
	Pivot    []float64      `json:"pivot"`
	Rotation []float64      `json:"rotation"`
	Cubes    []geometryCube `json:"cubes"`
}

type geometryCube struct {
	Origin   []float64 `json:"origin"`
	Size     []float64 `json:"size"`
	Pivot    []float64 `json:"pivot"`
	Rotation []float64 `json:"rotation"`
	Inflate  *float64  `json:"inflate"`
	UV       []float64 `json:"uv"`
	Texture  string    `json:"texture"`
	Mirror   *bool     `json:"mirror"`
}

type geometryShape struct {
	Description geometryDescription `json:"description"`
	Bones       []geometryBone      `json:"bones"`
}

type geometryDoc struct {
	FormatVersion string          `json:"format_version"`
	Geometry      json.RawMessage `json:"minecraft:geometry"`
	geometryShape
}

// loadGeometry 解析几何定义（Bedrock 1.12 风格）并建立骨骼/立方体。
func loadGeometry(ctx context.Context, c Container, rel string, textureIDs []string, lim Limits, m *RawModel) error {
	raw, err := c.Read(ctx, rel, lim.MaxEntryBytes)
	if err != nil {
		return err
	}
	shape, version, err := parseGeometry(raw)
	if err != nil {
		return err
	}
	m.Match.Version = version
	m.GeometryID = shape.Description.Identifier
	m.TextureWidth = shape.Description.TextureWidth
	m.TextureHeight = shape.Description.TextureHeight
	if m.TextureWidth <= 0 || m.TextureHeight <= 0 {
		// 缺少纹理尺寸时按 16×16 处理（Bedrock 默认），并在 IR 侧保持确定性。
		m.TextureWidth, m.TextureHeight = 16, 16
	}
	if len(shape.Bones) > lim.MaxBones {
		return newError(ClassQuota, CodeBoneLimit, "geometry declares %d bones (limit %d)", len(shape.Bones), lim.MaxBones)
	}

	names := make(map[string]bool, len(shape.Bones))
	for _, b := range shape.Bones {
		if b.Name == "" {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeUnknownBone,
				Message: "bone without a name was ignored",
			})
			continue
		}
		if names[b.Name] {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeDuplicateBone,
				ScopeID: "bone:" + b.Name,
				Message: "duplicate bone name was ignored",
			})
			continue
		}
		names[b.Name] = true
	}

	emitted := make(map[string]bool, len(shape.Bones))
	for _, b := range shape.Bones {
		if b.Name == "" || !names[b.Name] {
			continue
		}
		if emitted[b.Name] {
			continue // 重名骨骼只保留第一次出现（上面已给诊断）
		}
		emitted[b.Name] = true
		parent := b.Parent
		if parent != "" && !boneDeclared(shape.Bones, parent) {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeUnknownBone,
				ScopeID: "bone:" + b.Name,
				Message: "parent bone is not declared; bone is treated as root",
			})
			parent = ""
		}
		if boneIsSelfOrCycle(shape.Bones, b.Name) {
			parent = ""
		}
		m.Bones = append(m.Bones, RawBone{
			ID:       b.Name,
			Parent:   parent,
			Pivot:    vec3Of(b.Pivot),
			Rotation: vec3Of(b.Rotation),
		})
		for _, cube := range b.Cubes {
			if len(m.Cubes) >= maxCubes {
				m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
					Code:    CodeCubeLimit,
					ScopeID: "bone:" + b.Name,
					Message: "cube count exceeds the first-release limit",
				})
				break
			}
			texID := ""
			if cube.Texture != "" {
				texID = sanitizeID(cube.Texture)
			} else if len(textureIDs) > 0 {
				texID = textureIDs[0]
			}
			inflate := 0.0
			if cube.Inflate != nil {
				inflate = *cube.Inflate
			}
			mirrored := cube.Mirror != nil && *cube.Mirror
			m.Cubes = append(m.Cubes, RawCube{
				ID:        "cube:" + b.Name + ":" + strconv.Itoa(len(m.Cubes)),
				BoneID:    b.Name,
				TextureID: texID,
				Origin:    vec3Of(cube.Origin),
				Size:      vec3Of(cube.Size),
				Pivot:     vec3Of(cube.Pivot),
				Rotation:  vec3Of(cube.Rotation),
				Inflate:   inflate,
				UV:        vec2Of(cube.UV),
				Mirrored:  mirrored,
			})
		}
	}
	if len(m.Bones) == 0 {
		return newError(ClassCorrupt, CodeMissingGeometry, "geometry has no usable bones")
	}
	return nil
}

func parseGeometry(raw []byte) (geometryShape, string, error) {
	var doc geometryDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return geometryShape{}, "", newError(ClassCorrupt, CodeInvalidJSON, "geometry file is not valid json")
	}
	version := doc.FormatVersion
	if len(doc.Geometry) > 0 {
		var shapes []geometryShape
		if err := json.Unmarshal(doc.Geometry, &shapes); err == nil {
			if len(shapes) == 0 {
				return geometryShape{}, version, newError(ClassCorrupt, CodeMissingGeometry, "geometry array is empty")
			}
			return shapes[0], version, nil
		}
		var single geometryShape
		if err := json.Unmarshal(doc.Geometry, &single); err != nil {
			return geometryShape{}, version, newError(ClassCorrupt, CodeInvalidJSON, "geometry payload is not valid json")
		}
		return single, version, nil
	}
	if len(doc.Bones) == 0 {
		return geometryShape{}, version, newError(ClassCorrupt, CodeMissingGeometry, "geometry has no bones")
	}
	return doc.geometryShape, version, nil
}

func boneDeclared(bones []geometryBone, name string) bool {
	for _, b := range bones {
		if b.Name == name {
			return true
		}
	}
	return false
}

// boneIsSelfOrCycle 报告骨骼是否是自己的父（自引用会形成环，IR 拓扑校验必拒）。
func boneIsSelfOrCycle(bones []geometryBone, name string) bool {
	seen := map[string]bool{name: true}
	cur := name
	for i := 0; i < len(bones)+1; i++ {
		var parent string
		found := false
		for _, b := range bones {
			if b.Name == cur {
				parent, found = b.Parent, true
				break
			}
		}
		if !found || parent == "" {
			return false
		}
		if seen[parent] {
			return true
		}
		seen[parent] = true
		cur = parent
	}
	return true
}

// ---------------------------------------------------------------------------
// 动画
// ---------------------------------------------------------------------------

type animationBone struct {
	Position json.RawMessage `json:"position"`
	Rotation json.RawMessage `json:"rotation"`
	Scale    json.RawMessage `json:"scale"`
}

type animationEntry struct {
	Loop            json.RawMessage          `json:"loop"`
	HoldOnLastFrame bool                     `json:"hold_on_last_frame"`
	AnimationLength float64                  `json:"animation_length"`
	Bones           map[string]animationBone `json:"bones"`
}

type animationDoc struct {
	FormatVersion string                    `json:"format_version"`
	Animations    map[string]animationEntry `json:"animations"`
}

// loadAnimations 解析全部动画；单个动画破损只影响该 clip（返回 broken=true）。
func loadAnimations(ctx context.Context, c Container, entries []Entry, lim Limits, m *RawModel) bool {
	boneSet := make(map[string]bool, len(m.Bones))
	for _, b := range m.Bones {
		boneSet[b.ID] = true
	}
	var files []string
	for _, e := range entries {
		if isAnimationFile(e.RelPath) {
			files = append(files, e.RelPath)
		}
	}
	sort.Strings(files)

	broken := false
	for _, rel := range files {
		raw, err := c.Read(ctx, rel, lim.MaxEntryBytes)
		if err != nil {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeBrokenAnimation,
				ScopeID: "file:" + path.Base(rel),
				Message: "animation file could not be read",
			})
			broken = true
			continue
		}
		var doc animationDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code:    CodeBrokenAnimation,
				ScopeID: "file:" + path.Base(rel),
				Message: "animation file is not valid json",
			})
			broken = true
			continue
		}
		names := make([]string, 0, len(doc.Animations))
		for name := range doc.Animations {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			clip, convErr := convertAnimation(name, doc.Animations[name], boneSet)
			if convErr != nil {
				m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
					Code:    CodeBrokenAnimation,
					ScopeID: "clip:" + name,
					Message: convErr.Error(),
				})
				broken = true
				continue
			}
			m.Animations = append(m.Animations, clip)
		}
	}
	return broken
}

func convertAnimation(name string, entry animationEntry, boneSet map[string]bool) (RawAnimation, error) {
	clip := RawAnimation{ID: name, LengthSec: entry.AnimationLength, Loop: LoopOnce}
	switch {
	case entry.HoldOnLastFrame || loopHoldsLastFrame(entry.Loop):
		clip.Loop = LoopHold
	case loopEnabled(entry.Loop):
		clip.Loop = LoopLoop
	}

	bones := make([]string, 0, len(entry.Bones))
	for bone := range entry.Bones {
		bones = append(bones, bone)
	}
	sort.Strings(bones)

	maxT := 0.0
	for _, boneID := range bones {
		if !boneSet[boneID] {
			return RawAnimation{}, newError(ClassCorrupt, CodeUnknownBone, "animation references an undeclared bone")
		}
		ch := entry.Bones[boneID]
		track := RawBoneTrack{BoneID: boneID}
		var err error
		if track.Position, err = parseChannel(ch.Position, false); err != nil {
			return RawAnimation{}, err
		}
		if track.Rotation, err = parseChannel(ch.Rotation, true); err != nil {
			return RawAnimation{}, err
		}
		if track.Scale, err = parseChannel(ch.Scale, true); err != nil {
			return RawAnimation{}, err
		}
		if len(track.Position) == 0 && len(track.Rotation) == 0 && len(track.Scale) == 0 {
			continue
		}
		for _, keys := range [][]RawKeyframe{track.Position, track.Rotation, track.Scale} {
			for _, k := range keys {
				if k.T > maxT {
					maxT = k.T
				}
			}
		}
		clip.Tracks = append(clip.Tracks, track)
	}
	if len(clip.Tracks) == 0 {
		return RawAnimation{}, newError(ClassCorrupt, CodeBrokenAnimation, "animation has no usable channels")
	}
	if clip.LengthSec <= 0 {
		clip.LengthSec = maxT
	}
	if clip.LengthSec <= 0 {
		clip.LengthSec = 0
	}
	if clip.LengthSec > 86400 {
		return RawAnimation{}, newError(ClassCorrupt, CodeBrokenAnimation, "animation length is out of range")
	}
	return clip, nil
}

// loopEnabled 解析 loop 字段（bool 或字符串）。
func loopEnabled(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.EqualFold(s, "true") || strings.EqualFold(s, "loop")
	}
	return false
}

// parseChannel 解析单通道关键帧；任何非法形态都使该动画成为"破损动画"。
func parseChannel(raw json.RawMessage, allowArrayAtZero bool) ([]RawKeyframe, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '[' {
		if !allowArrayAtZero {
			return nil, newError(ClassCorrupt, CodeBrokenAnimation, "channel must be keyed by time")
		}
		v, err := parseVec3(trimmed)
		if err != nil {
			return nil, err
		}
		return []RawKeyframe{{T: 0, V: v}}, nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &keys); err != nil {
		return nil, newError(ClassCorrupt, CodeBrokenAnimation, "channel is not keyed by time")
	}
	out := make([]RawKeyframe, 0, len(keys))
	for key, val := range keys {
		t, err := strconv.ParseFloat(strings.TrimSpace(key), 64)
		if err != nil || t < 0 {
			return nil, newError(ClassCorrupt, CodeBrokenAnimation, "keyframe time is invalid")
		}
		value, err := parseKeyframeValue(val)
		if err != nil {
			return nil, err
		}
		out = append(out, RawKeyframe{T: t, V: value, Curve: "linear"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].T < out[j].T })
	return out, nil
}

// parseKeyframeValue 接受 [x,y,z] 或 {"pre":…,"post":…} 形态。
func parseKeyframeValue(raw json.RawMessage) (Vec3, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "keyframe value is missing")
	}
	if trimmed[0] == '[' {
		return parseVec3(trimmed)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "keyframe value is invalid")
	}
	for _, key := range []string{"post", "pre"} {
		if v, ok := obj[key]; ok {
			return parseVec3(bytes.TrimSpace(v))
		}
	}
	return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "keyframe value has no usable component")
}

func parseVec3(raw []byte) (Vec3, error) {
	var vals []float64
	if err := json.Unmarshal(raw, &vals); err != nil {
		return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "vector is not numeric")
	}
	if len(vals) != 3 {
		return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "vector must have 3 components")
	}
	for _, v := range vals {
		if !finite(v) {
			return Vec3{}, newError(ClassCorrupt, CodeBrokenAnimation, "vector component is not finite")
		}
	}
	return Vec3{vals[0], vals[1], vals[2]}, nil
}

func finite(f float64) bool { return f == f && f <= 1e308 && f >= -1e308 }

func vec3Of(vals []float64) Vec3 {
	if len(vals) != 3 {
		return Vec3{}
	}
	for _, v := range vals {
		if !finite(v) {
			return Vec3{}
		}
	}
	return Vec3{vals[0], vals[1], vals[2]}
}

func vec2Of(vals []float64) Vec2 {
	if len(vals) != 2 {
		return Vec2{}
	}
	for _, v := range vals {
		if !finite(v) {
			return Vec2{}
		}
	}
	return Vec2{vals[0], vals[1]}
}

// ---------------------------------------------------------------------------
// 轮盘
// ---------------------------------------------------------------------------

type extraAnimation struct {
	Name      string `json:"name"`
	Animation string `json:"animation"`
	Icon      string `json:"icon"`
}

type rouletteGroup struct {
	Name       string   `json:"name"`
	Animations []string `json:"animations"`
}

type rouletteDoc struct {
	ExtraAnimations []extraAnimation `json:"extra_animations"`
	Groups          []rouletteGroup  `json:"extra_animation_classify"`
}

type rouletteSource struct {
	items  []extraAnimation
	groups []rouletteGroup
}

// loadRoulette 生成轮盘菜单；返回是否存在无法解析的槽位（用于 wheel=partial）。
func loadRoulette(manifest manifestDoc, entries []Entry, ctx context.Context, c Container, lim Limits, m *RawModel) bool {
	src := rouletteSource{
		items:  manifest.ExtraAnimation,
		groups: manifest.ExtraAnimationClass,
	}
	if rel, ok := firstEntry(entries, isRouletteFile); ok {
		if raw, err := c.Read(ctx, rel, lim.MaxEntryBytes); err == nil {
			var doc rouletteDoc
			if jsonErr := json.Unmarshal(raw, &doc); jsonErr == nil {
				src.items = append(src.items, doc.ExtraAnimations...)
				src.groups = append(src.groups, doc.Groups...)
			} else {
				m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
					Code:    CodeBrokenAnimation,
					ScopeID: "file:" + path.Base(rel),
					Message: "roulette definition is not valid json",
				})
			}
		}
	}
	if len(src.items) == 0 && len(src.groups) == 0 {
		return false
	}

	clipSet := make(map[string]bool, len(m.Animations))
	for _, a := range m.Animations {
		clipSet[a.ID] = true
	}
	byName := make(map[string]extraAnimation, len(src.items))
	for _, it := range src.items {
		byName[it.Name] = it
	}

	missing := false
	root := RawMenu{ID: "menu:root", Label: ""}
	submenus := make([]RawMenu, 0, len(src.groups))
	claimed := map[string]bool{}

	appendItem := func(menu *RawMenu, item RawMenuItem) bool {
		if len(menu.Items) >= maxMenuItems {
			return false
		}
		item.Slot = len(menu.Items)
		menu.Items = append(menu.Items, item)
		return true
	}

	for gi, group := range src.groups {
		if len(submenus)+1 >= maxMenus {
			break
		}
		sub := RawMenu{ID: "menu:classify." + strconv.Itoa(gi), Label: group.Name}
		for _, name := range group.Animations {
			it, ok := byName[name]
			if !ok {
				appendItem(&sub, RawMenuItem{Label: name, Action: RawAction{Kind: "unsupported", Reason: CodeMissingClip}})
				missing = true
				continue
			}
			claimed[name] = true
			item, ok2 := wheelItem(it, clipSet, m)
			if !ok2 {
				missing = true
			}
			if !appendItem(&sub, item) {
				m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
					Code: CodeMenuTruncated, ScopeID: sub.ID,
					Message: "menu slots exceeded the first-release limit",
				})
				break
			}
		}
		if len(sub.Items) == 0 {
			continue
		}
		submenus = append(submenus, sub)
		appendItem(&root, RawMenuItem{
			Label:  group.Name,
			Action: RawAction{Kind: "submenu", MenuID: sub.ID},
		})
	}

	for _, it := range src.items {
		if claimed[it.Name] {
			continue
		}
		item, ok := wheelItem(it, clipSet, m)
		if !ok {
			missing = true
		}
		if !appendItem(&root, item) {
			m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
				Code: CodeMenuTruncated, ScopeID: root.ID,
				Message: "menu slots exceeded the first-release limit",
			})
			break
		}
	}

	m.Menus = append(m.Menus, root)
	m.Menus = append(m.Menus, submenus...)
	return missing
}

// wheelItem 把一个 extra animation 声明转成轮盘槽位。
func wheelItem(it extraAnimation, clipSet map[string]bool, m *RawModel) (RawMenuItem, bool) {
	label := it.Name
	if label == "" {
		label = it.Animation
	}
	if label == "" {
		label = "unsupported"
	}
	if it.Animation != "" && clipSet[it.Animation] {
		return RawMenuItem{Label: label, Action: RawAction{Kind: "play", ClipID: it.Animation}}, true
	}
	m.Diagnostics = append(m.Diagnostics, domain.Diagnostic{
		Code:    CodeMissingClip,
		ScopeID: "clip:" + it.Animation,
		Message: "wheel slot references an animation that is not available",
	})
	return RawMenuItem{Label: label, Action: RawAction{Kind: "unsupported", Reason: CodeMissingClip}}, false
}

// sanitizeID 把任意名字收敛到 IR 允许的 ID 字符集与长度。
func sanitizeID(s string) string {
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

// loopHoldsLastFrame 识别 Bedrock 的 "loop": "hold_on_last_frame" 写法。
//
// 官方动画格式用这个字符串表达「播一次并停在末帧」，等价于 IR 的 loop=hold；
// 旧实现只认 hold_on_last_frame 布尔字段，会把这类动画错误降级成 once。
func loopHoldsLastFrame(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	return strings.EqualFold(s, "hold_on_last_frame")
}
