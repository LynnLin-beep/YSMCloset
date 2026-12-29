package formats

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// probeReadBytes 是探测阶段允许读取的单文件上限（只用于读结构头部，不解析全部内容）。
const probeReadBytes = 64 << 10

// ProbeSource 只依据签名与结构探测格式：不启动 worker，不写盘，不信任扩展名。
func ProbeSource(ctx context.Context, src BoundedSource, lim Limits) (FormatMatch, error) {
	if src == nil {
		return FormatMatch{}, newError(ClassCorrupt, CodeUnreadableSnapshot, "nil source")
	}
	lim = lim.WithDefaults()
	// 读满头部窗口：`.ysm` 的版本字节与受保护标记位都在前 16 字节内（见 ysm.go）。
	head, err := src.ReadHead(ctx, YSMHeaderLen)
	if err != nil {
		return FormatMatch{}, err
	}

	hint := extensionHint(src.Kind())
	baseFamily := FamilyPlainDir
	structureEvidence := "structure_dir"
	switch {
	case isZipMagic(head):
		baseFamily = FamilyPlainZip
		structureEvidence = "zip_magic"
	case isYSMMagic(head):
		// 家族/版本/分桶/受保护证据统一由 ProbeYSMHeader 给出，避免两处口径漂移。
		h, _ := ProbeYSMHeader(head)
		m := h.Match
		if hint != "" {
			m.Evidence = append(m.Evidence, Evidence{Code: "extension_hint", Detail: hint})
		}
		return m, nil
	case src.Kind() == domain.FileDir:
		// 目录没有魔数：结构就是证据。
	default:
		return unknownMatch(0.1, "no_structure"), nil
	}

	return probeStructure(ctx, src, lim, baseFamily, structureEvidence, hint)
}

// probeStructure 读取条目列表与结构头部（geometry/manifest），决定家族与版本。
func probeStructure(ctx context.Context, src BoundedSource, lim Limits, baseFamily Family, structureEvidence, hint string) (FormatMatch, error) {
	entries, err := src.List(ctx, lim.MaxZipEntries, lim.MaxDepth)
	if err != nil {
		switch {
		case isNoStructureError(err):
			// 有容器但无可识别结构：登记 unknown，不当损坏。
			m := unknownMatch(0.2, "no_structure")
			m.Evidence = append(m.Evidence, Evidence{Code: structureEvidence})
			return m, nil
		case isAmbiguousRootError(err):
			m := FormatMatch{Family: baseFamily, Confidence: 0.3, Evidence: []Evidence{
				{Code: structureEvidence},
				{Code: "ambiguous_root"},
			}}
			if hint != "" {
				m.Evidence = append(m.Evidence, Evidence{Code: "extension_hint", Detail: hint})
			}
			return m, nil
		default:
			return FormatMatch{}, err
		}
	}

	m := FormatMatch{Family: baseFamily, Evidence: []Evidence{{Code: structureEvidence}}}
	if hint != "" {
		m.Evidence = append(m.Evidence, Evidence{Code: "extension_hint", Detail: hint})
	}

	manifestRel, hasManifest := firstEntry(entries, isManifestFile)
	geomRel, hasGeometry := firstEntry(entries, isGeometryFile)
	_, hasAnimation := anyEntry(entries, isAnimationFile)
	_, hasTexture := anyEntry(entries, isTextureFile)

	switch {
	case hasManifest:
		raw, readErr := src.Read(ctx, manifestRel, probeReadBytes)
		if readErr != nil {
			return FormatMatch{}, readErr
		}
		doc, parseErr := parseManifest(raw)
		switch {
		case parseErr != nil:
			m.Evidence = append(m.Evidence, Evidence{Code: "invalid_json", Detail: path.Base(manifestRel)})
			m.Confidence = 0.5
		default:
			m.Evidence = append(m.Evidence, Evidence{Code: "manifest_file", Detail: path.Base(manifestRel)})
			m.Version = doc.version()
			m.Confidence = 0.75
			// 归档里带 YSM 专有清单字段时按 ysm 家族登记（目录按明文目录登记）。
			if baseFamily == FamilyPlainZip && doc.ysmSpecific() {
				m.Family = FamilyYSM
				m.Evidence = append(m.Evidence, Evidence{Code: "ysm_manifest"})
			}
		}
	case hasGeometry:
		raw, readErr := src.Read(ctx, geomRel, probeReadBytes)
		if readErr != nil {
			return FormatMatch{}, readErr
		}
		m.Evidence = append(m.Evidence, Evidence{Code: "geometry_file", Detail: path.Base(geomRel)})
		m.Confidence = 0.8
		doc, parseErr := parseGeometryHeader(raw)
		if parseErr == nil {
			m.Version = doc.FormatVersion
		} else {
			m.Evidence = append(m.Evidence, Evidence{Code: "invalid_json", Detail: path.Base(geomRel)})
			m.Confidence = 0.4
		}
	default:
		return unknownMatch(0.2, "no_structure"), nil
	}

	if hasAnimation {
		m.Evidence = append(m.Evidence, Evidence{Code: "animation_file"})
		m.Confidence += 0.05
	}
	if hasTexture {
		m.Evidence = append(m.Evidence, Evidence{Code: "texture_file"})
		m.Confidence += 0.05
	}
	if m.Family == FamilyYSM {
		m.VersionBucket = versionBucket(m.Version)
	}
	if m.Confidence > 0.95 {
		m.Confidence = 0.95
	}
	return m, nil
}

func unknownMatch(confidence float64, code string) FormatMatch {
	return FormatMatch{
		Family:     FamilyUnknown,
		Confidence: confidence,
		Evidence:   []Evidence{{Code: code}},
	}
}

// extensionHint 返回扩展名线索（只作为证据记录，不作为判定依据）。
func extensionHint(kind domain.FileKind) string {
	switch kind {
	case domain.FileYSM:
		return ".ysm"
	case domain.FileZip:
		return ".zip"
	case domain.FileDir:
		return ""
	}
	return ""
}

// geometryHeader 是探测阶段需要的几何头部字段。
type geometryHeader struct {
	FormatVersion string          `json:"format_version"`
	Geometry      json.RawMessage `json:"minecraft:geometry"`
}

// manifestHeader 是探测阶段需要的清单头部字段。
type manifestHeader struct {
	FormatVersion string `json:"format_version"`
	// MinEngineVersion 是作者声明的最低引擎版本。**必须用 RawMessage**：Bedrock 导出
	// 工具常把它写成数组 `[1,16,0]`，声明成 string 会让整份 json.Unmarshal 失败，
	// 于是 probe 把一篇完好清单降级成 invalid_json/Confidence 0.5/Version=""，
	// 并连带丢掉 format_version 与 YSM 专有字段（"未知版本"被误报成"清单坏了"）。
	// 宽容解析放在 manifest.go 的 parseEngineVersion（与 Model/ExtraAnimation 同一种写法）。
	MinEngineVersion json.RawMessage `json:"min_engine_version"`
	ModelVersion     string          `json:"model_version"`
	Model            json.RawMessage `json:"model"`
	ExtraAnimation   json.RawMessage `json:"extra_animation"`
	Roulette         json.RawMessage `json:"roulette"`
	YSM              json.RawMessage `json:"ysm"`
}

func (m manifestHeader) version() string {
	if m.FormatVersion != "" {
		return m.FormatVersion
	}
	return m.ModelVersion
}

// ysmSpecific 报告清单是否声明了 YSM 专有字段。
func (m manifestHeader) ysmSpecific() bool {
	return len(m.ExtraAnimation) > 0 || len(m.Roulette) > 0 || len(m.YSM) > 0
}

func parseGeometryHeader(raw []byte) (geometryHeader, error) {
	var h geometryHeader
	if err := json.Unmarshal(raw, &h); err != nil {
		return geometryHeader{}, err
	}
	return h, nil
}

func parseManifest(raw []byte) (manifestHeader, error) {
	var h manifestHeader
	if err := json.Unmarshal(raw, &h); err != nil {
		return manifestHeader{}, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return manifestHeader{}, errEmptyJSON
	}
	return h, nil
}

// errEmptyJSON 表示空清单文件。
var errEmptyJSON = newError(ClassCorrupt, CodeInvalidJSON, "empty json document")
