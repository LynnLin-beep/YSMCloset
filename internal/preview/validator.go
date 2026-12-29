package preview

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// SchemaVersion 是 ModelIR 版本；与 api/preview-ir.schema.json 的 const 一致。
const SchemaVersion = "ysmcloset.preview/1"

// schemaID 是冻结 schema 的 $id。
const schemaID = "https://ysmcloset.local/schema/preview-ir/1.json"

// 诊断码（稳定，供 httpapi 与前端展示）。
const (
	// CodeSchemaInvalid：不满足冻结 JSON Schema（含非法 JSON）。
	CodeSchemaInvalid = "IR_SCHEMA_INVALID"
	// CodeUnknownSchema：schema 版本不是 ysmcloset.preview/1。
	CodeUnknownSchema = "IR_UNKNOWN_SCHEMA"
	// CodeDuplicateID：同一命名空间内 ID 重复。
	CodeDuplicateID = "IR_DUPLICATE_ID"
	// CodeMissingParent：骨骼父节点不存在。
	CodeMissingParent = "IR_MISSING_PARENT"
	// CodeBoneCycle：骨骼父子关系成环。
	CodeBoneCycle = "IR_BONE_CYCLE"
	// CodeUnknownResource：引用了未声明的资源。
	CodeUnknownResource = "IR_UNKNOWN_RESOURCE"
	// CodeUnknownReference：引用了不存在的骨骼/材质/菜单/clip。
	CodeUnknownReference = "IR_UNKNOWN_REFERENCE"
	// CodeNonFinite：数值不是有限数（NaN/Inf）。
	CodeNonFinite = "IR_NON_FINITE"
	// CodeOutOfRange：数值或索引越界。
	CodeOutOfRange = "IR_OUT_OF_RANGE"
)

// maxAbsNumber 是 IR 数值的全局上限：任何超出它的数都视为越界（失败关闭）。
const maxAbsNumber = 1e6

//go:embed schema/preview-ir.schema.json
var schemaJSON []byte

// embeddedSchema 返回嵌入的 schema 字节（供漂移测试比对）。
func embeddedSchema() []byte { return schemaJSON }

var (
	schemaOnce  sync.Once
	schemaValue *jsonschema.Schema
	schemaErr   error
)

// compileSchema 编译嵌入的冻结 schema（只做一次）。
func compileSchema() (*jsonschema.Schema, error) {
	schemaOnce.Do(func() {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
		if err != nil {
			schemaErr = fmt.Errorf("parse embedded schema: %w", err)
			return
		}
		c := jsonschema.NewCompiler()
		if err := c.AddResource(schemaID, doc); err != nil {
			schemaErr = fmt.Errorf("add embedded schema: %w", err)
			return
		}
		sch, err := c.Compile(schemaID)
		if err != nil {
			schemaErr = fmt.Errorf("compile embedded schema: %w", err)
			return
		}
		schemaValue = sch
	})
	return schemaValue, schemaErr
}

// Validator 校验 ModelIR v1：JSON Schema + 骨骼拓扑 + 唯一 ID + 资源引用 + 数值有限/范围。
type Validator struct {
	schema *jsonschema.Schema
}

// NewValidator 构造校验器。嵌入的 schema 是常量：编译失败属于构建错误，直接 panic。
func NewValidator() *Validator {
	sch, err := compileSchema()
	if err != nil {
		panic("preview: embedded IR schema does not compile: " + err.Error())
	}
	return &Validator{schema: sch}
}

// Validate 返回全部诊断；只要存在致命项就同时返回 *domain.ValidationError（映射 422）。
func (v *Validator) Validate(ir []byte) ([]domain.Diagnostic, error) {
	findings := &findingSet{}
	if v == nil || v.schema == nil {
		findings.add(CodeSchemaInvalid, "", "validator is not initialised")
		return findings.diagnostics(), findings.err()
	}

	doc, err := parseJSONDocument(ir)
	if err != nil {
		findings.add(CodeSchemaInvalid, "", "IR is not valid JSON: "+truncate(err.Error(), 200))
		return findings.diagnostics(), findings.err()
	}

	// 有限性先行：1e999 这类数值在 schema 眼里仍是 number，必须单独拦。
	if bad := scanNumbers(doc, func(num json.Number) (code, msg string) {
		f, ferr := num.Float64()
		if ferr != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return CodeNonFinite, "numeric value is not finite"
		}
		return "", ""
	}); len(bad) > 0 {
		for _, b := range bad {
			findings.add(b.code, "", b.msg)
		}
		return findings.diagnostics(), findings.err()
	}

	top, _ := doc.(map[string]any)
	if schema, ok := top["schema"].(string); !ok || schema != SchemaVersion {
		findings.add(CodeUnknownSchema, "schema",
			fmt.Sprintf("IR schema must be %q", SchemaVersion))
	}

	if err := v.schema.Validate(doc); err != nil {
		findings.add(CodeSchemaInvalid, "", "IR does not satisfy the frozen schema: "+truncate(err.Error(), 400))
		return findings.diagnostics(), findings.err()
	}

	// 全局数值范围（schema 未对每个维度设上限，这里统一收紧）。
	for _, b := range scanNumbers(doc, func(num json.Number) (code, msg string) {
		f, ferr := num.Float64()
		if ferr != nil {
			return CodeOutOfRange, "numeric value cannot be represented"
		}
		if math.Abs(f) > maxAbsNumber {
			return CodeOutOfRange, fmt.Sprintf("numeric value %v exceeds the IR range limit", f)
		}
		return "", ""
	}) {
		findings.add(b.code, "", b.msg)
	}

	var irModel IR
	dec := json.NewDecoder(bytes.NewReader(ir))
	if err := dec.Decode(&irModel); err != nil {
		findings.add(CodeSchemaInvalid, "", "IR could not be decoded into the ModelIR structure")
		return findings.diagnostics(), findings.err()
	}
	checkSemantics(&irModel, findings)
	return findings.diagnostics(), findings.err()
}

// parseJSONDocument 用 UseNumber 解析，保留数字原文以避免精度/溢出被静默吞掉。
func parseJSONDocument(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the IR document")
	}
	return doc, nil
}

type scanHit struct {
	code string
	msg  string
}

// scanNumbers 遍历 JSON 树里的每个数字，返回命中的诊断。
func scanNumbers(v any, check func(json.Number) (code, msg string)) []scanHit {
	var hits []scanHit
	var walk func(any)
	walk = func(node any) {
		switch t := node.(type) {
		case json.Number:
			if code, msg := check(t); code != "" {
				hits = append(hits, scanHit{code: code, msg: msg})
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		case map[string]any:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(v)
	return hits
}

// findingSet 收集诊断与字段级错误。
type findingSet struct {
	diags  []domain.Diagnostic
	fields []domain.FieldError
}

func (f *findingSet) add(code, scope, msg string) {
	f.diags = append(f.diags, domain.Diagnostic{Code: code, ScopeID: scope, Message: msg})
	f.fields = append(f.fields, domain.FieldError{Field: code, Reason: msg})
}

func (f *findingSet) diagnostics() []domain.Diagnostic { return f.diags }

func (f *findingSet) err() error {
	if len(f.fields) == 0 {
		return nil
	}
	return domain.NewValidation(f.fields...)
}

// checkSemantics 检查 schema 无法表达的约束：唯一 ID、骨骼拓扑、引用完整性与索引边界。
func checkSemantics(ir *IR, f *findingSet) {
	boneIDs := make(map[string]bool, len(ir.Scene.Skeletons))
	for _, s := range ir.Scene.Skeletons {
		if boneIDs[s.ID] {
			f.add(CodeDuplicateID, "skeleton:"+s.ID, "duplicate skeleton id")
		}
		boneIDs[s.ID] = true
	}

	materialIDs := make(map[string]bool, len(ir.Scene.Materials))
	for _, m := range ir.Scene.Materials {
		if materialIDs[m.ID] {
			f.add(CodeDuplicateID, "material:"+m.ID, "duplicate material id")
		}
		materialIDs[m.ID] = true
	}

	resourceIDs := make(map[string]bool, len(ir.Resources))
	for _, r := range ir.Resources {
		if resourceIDs[r.ID] {
			f.add(CodeDuplicateID, "resource:"+r.ID, "duplicate resource id")
		}
		resourceIDs[r.ID] = true
	}

	clipIDs := make(map[string]bool, len(ir.Clips))
	for _, c := range ir.Clips {
		if clipIDs[c.ID] {
			f.add(CodeDuplicateID, "clip:"+c.ID, "duplicate clip id")
		}
		clipIDs[c.ID] = true
	}

	menuIDs := make(map[string]bool)
	if ir.Roulette != nil {
		for _, m := range ir.Roulette.Menus {
			if menuIDs[m.ID] {
				f.add(CodeDuplicateID, "menu:"+m.ID, "duplicate menu id")
			}
			menuIDs[m.ID] = true
		}
	}

	meshIDs := make(map[string]bool, len(ir.Scene.Meshes))
	for _, m := range ir.Scene.Meshes {
		if meshIDs[m.ID] {
			f.add(CodeDuplicateID, "mesh:"+m.ID, "duplicate mesh id")
		}
		meshIDs[m.ID] = true
	}

	// 骨骼拓扑：父必须存在，且不能成环。
	parentOf := make(map[string]string, len(ir.Scene.Skeletons))
	for _, s := range ir.Scene.Skeletons {
		if s.ParentID != nil && *s.ParentID != "" {
			parentOf[s.ID] = *s.ParentID
		}
	}
	for _, s := range ir.Scene.Skeletons {
		parent, hasParent := parentOf[s.ID]
		if !hasParent {
			continue
		}
		if !boneIDs[parent] {
			f.add(CodeMissingParent, "skeleton:"+s.ID, "parent skeleton is not declared")
			continue
		}
		if hasCycle(parentOf, s.ID, len(ir.Scene.Skeletons)) {
			f.add(CodeBoneCycle, "skeleton:"+s.ID, "skeleton parent chain forms a cycle")
		}
	}

	// 网格引用与索引边界。
	for _, m := range ir.Scene.Meshes {
		if !boneIDs[m.SkeletonID] {
			f.add(CodeUnknownReference, "mesh:"+m.ID, "skeletonId does not exist")
		}
		if m.MaterialID != nil && *m.MaterialID != "" && !materialIDs[*m.MaterialID] {
			f.add(CodeUnknownReference, "mesh:"+m.ID, "materialId does not exist")
		}
		if len(m.Positions)%3 != 0 {
			f.add(CodeOutOfRange, "mesh:"+m.ID, "positions length is not a multiple of 3")
		}
		if len(m.UVs)%2 != 0 {
			f.add(CodeOutOfRange, "mesh:"+m.ID, "uvs length is not a multiple of 2")
		}
		vertexCount := len(m.Positions) / 3
		for _, idx := range m.Triangles {
			if idx < 0 || idx >= vertexCount {
				f.add(CodeOutOfRange, "mesh:"+m.ID, "triangle index is outside the vertex range")
				break
			}
		}
	}

	// 材质与事件引用的资源必须已声明。
	for _, mat := range ir.Scene.Materials {
		if mat.ResourceID != nil && *mat.ResourceID != "" && !resourceIDs[*mat.ResourceID] {
			f.add(CodeUnknownResource, "material:"+mat.ID, "resourceId does not exist")
		}
	}

	// 动画：骨骼引用、关键帧时间不越过时长。
	for _, c := range ir.Clips {
		for _, track := range c.Tracks {
			if !boneIDs[track.BoneID] {
				f.add(CodeUnknownReference, "clip:"+c.ID, "track boneId does not exist")
			}
			for _, keys := range [][]Keyframe{track.Position, track.Rotation, track.Scale} {
				for _, k := range keys {
					if k.T > c.DurationSec+1e-6 {
						f.add(CodeOutOfRange, "clip:"+c.ID, "keyframe time exceeds the clip duration")
						break
					}
				}
			}
		}
		for _, ev := range c.Events {
			if ev.ResourceID != nil && *ev.ResourceID != "" && !resourceIDs[*ev.ResourceID] {
				f.add(CodeUnknownResource, "clip:"+c.ID, "event resourceId does not exist")
			}
		}
	}

	// 轮盘：根菜单存在，动作引用可解析。
	if ir.Roulette != nil {
		if !menuIDs[ir.Roulette.RootID] {
			f.add(CodeUnknownReference, "roulette", "rootId does not exist")
		}
		for _, menu := range ir.Roulette.Menus {
			for _, item := range menu.Items {
				switch item.Action.Kind {
				case "play":
					if item.Action.ClipID == nil || !clipIDs[*item.Action.ClipID] {
						f.add(CodeUnknownReference, "menu:"+menu.ID, "play action references a missing clip")
					}
				case "submenu":
					if item.Action.MenuID == nil || !menuIDs[*item.Action.MenuID] {
						f.add(CodeUnknownReference, "menu:"+menu.ID, "submenu action references a missing menu")
					}
				case "unsupported":
					if item.Action.ReasonCode == nil || *item.Action.ReasonCode == "" {
						f.add(CodeUnknownReference, "menu:"+menu.ID, "unsupported action must carry a reason code")
					}
				}
			}
		}
	}
}

// hasCycle 从 id 出发沿 parentId 上行，若回到已见节点即成环。
func hasCycle(parent map[string]string, id string, maxSteps int) bool {
	seen := map[string]bool{id: true}
	cur := id
	for i := 0; i <= maxSteps; i++ {
		next, ok := parent[cur]
		if !ok || next == "" {
			return false
		}
		if seen[next] {
			return true
		}
		seen[next] = true
		cur = next
	}
	return true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return "…"
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
