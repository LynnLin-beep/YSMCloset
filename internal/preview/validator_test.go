package preview

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// validIR 是校验器的最小合法样本（结构完整、引用自洽）。
func validIR() map[string]any {
	return map[string]any{
		"schema":     "ysmcloset.preview/1",
		"modelId":    "model-1",
		"revisionId": "rev-1",
		"scene": map[string]any{
			"skeletons": []any{
				map[string]any{"id": "root", "pivot": []any{0, 0, 0}},
				map[string]any{"id": "arm", "parentId": "root", "pivot": []any{0.125, 0.625, 0}},
			},
			"meshes": []any{
				map[string]any{
					"id": "mesh:arm:0", "skeletonId": "arm", "materialId": "material:texture",
					"positions": []any{0, 0, 0, 1, 0, 0, 1, 1, 0},
					"uvs":       []any{0, 0, 1, 0, 1, 1},
					"triangles": []any{0, 1, 2},
				},
			},
			"materials": []any{
				map[string]any{"id": "material:texture", "resourceId": "texture", "alphaMode": "cutout"},
			},
		},
		"resources": []any{
			map[string]any{"id": "texture", "mediaType": "image/png", "size": 128},
		},
		"clips": []any{
			map[string]any{
				"id": "animation.idle", "durationSec": 2.0, "loop": "loop",
				"tracks": []any{
					map[string]any{
						"boneId": "arm",
						"position": []any{
							map[string]any{"t": 0, "v": []any{0, 0, 0}},
						},
						"rotation": []any{
							map[string]any{"t": 1, "v": []any{0, math.Pi / 4, 0}, "curve": "linear"},
						},
						"scale": []any{},
					},
				},
				"events": []any{},
			},
		},
		"roulette": map[string]any{
			"rootId": "menu:root",
			"menus": []any{
				map[string]any{
					"id": "menu:root", "label": "轮盘",
					"items": []any{
						map[string]any{"label": "挥手", "slot": 0, "action": map[string]any{"kind": "play", "clipId": "animation.idle"}},
					},
				},
			},
		},
		"warnings": []any{},
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func validate(t *testing.T, v any) ([]domain.Diagnostic, error) {
	t.Helper()
	return NewValidator().Validate(mustJSON(t, v))
}

func requireCode(t *testing.T, diags []domain.Diagnostic, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Validate = nil error, want diagnostic %s (diags %+v)", code, diags)
	}
	for _, d := range diags {
		if d.Code == code {
			return
		}
	}
	t.Fatalf("diagnostics = %+v, want code %s (error %v)", diags, code, err)
}

func TestValidateAcceptsValidIR(t *testing.T) {
	diags, err := validate(t, validIR())
	if err != nil {
		t.Fatalf("Validate(valid) error = %v (diags %+v)", err, diags)
	}
	if len(diags) != 0 {
		t.Fatalf("diagnostics = %+v, want none", diags)
	}
}

func TestValidateRejectsUnknownSchema(t *testing.T) {
	ir := validIR()
	ir["schema"] = "ysmcloset.preview/2"
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeUnknownSchema)
}

func TestValidateRejectsMissingParent(t *testing.T) {
	ir := validIR()
	ir["scene"].(map[string]any)["skeletons"] = []any{
		map[string]any{"id": "arm", "parentId": "ghost", "pivot": []any{0, 0, 0}},
	}
	ir["scene"].(map[string]any)["meshes"] = []any{}
	ir["clips"] = []any{}
	ir["roulette"] = nil
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeMissingParent)
}

func TestValidateRejectsBoneCycle(t *testing.T) {
	ir := validIR()
	ir["scene"].(map[string]any)["skeletons"] = []any{
		map[string]any{"id": "a", "parentId": "b", "pivot": []any{0, 0, 0}},
		map[string]any{"id": "b", "parentId": "a", "pivot": []any{0, 0, 0}},
	}
	ir["scene"].(map[string]any)["meshes"] = []any{}
	ir["clips"] = []any{}
	ir["roulette"] = nil
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeBoneCycle)
}

func TestValidateRejectsDuplicateIDs(t *testing.T) {
	ir := validIR()
	ir["scene"].(map[string]any)["skeletons"] = []any{
		map[string]any{"id": "root", "pivot": []any{0, 0, 0}},
		map[string]any{"id": "root", "parentId": nil, "pivot": []any{1, 0, 0}},
	}
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeDuplicateID)
}

func TestValidateRejectsNonFiniteNumbers(t *testing.T) {
	raw := strings.Replace(
		string(mustJSON(t, validIR())),
		`"positions":[0,0,0,1,0,0,1,1,0]`,
		`"positions":[0,0,0,1e999,0,0,1,1,0]`,
		1,
	)
	diags, err := NewValidator().Validate([]byte(raw))
	requireCode(t, diags, err, CodeNonFinite)
}

func TestValidateRejectsOutOfRangeNumbers(t *testing.T) {
	ir := validIR()
	ir["scene"].(map[string]any)["meshes"] = []any{
		map[string]any{
			"id": "mesh:big", "skeletonId": "arm",
			"positions": []any{0, 0, 0, 1e9, 0, 0, 1, 1, 0},
			"uvs":       []any{0, 0, 1, 0, 1, 1},
			"triangles": []any{0, 1, 2},
		},
	}
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeOutOfRange)
}

func TestValidateRejectsOutOfRangeTriangleIndex(t *testing.T) {
	ir := validIR()
	mesh := ir["scene"].(map[string]any)["meshes"].([]any)[0].(map[string]any)
	mesh["triangles"] = []any{0, 1, 9}
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeOutOfRange)
}

func TestValidateRejectsUnknownResourceReference(t *testing.T) {
	ir := validIR()
	mat := ir["scene"].(map[string]any)["materials"].([]any)[0].(map[string]any)
	mat["resourceId"] = "texture_missing"
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeUnknownResource)
}

func TestValidateRejectsUnknownReference(t *testing.T) {
	ir := validIR()
	menu := ir["roulette"].(map[string]any)["menus"].([]any)[0].(map[string]any)
	item := menu["items"].([]any)[0].(map[string]any)
	item["action"] = map[string]any{"kind": "play", "clipId": "clip_missing"}
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeUnknownReference)
}

func TestValidateRejectsKeyframeBeyondDuration(t *testing.T) {
	ir := validIR()
	clip := ir["clips"].([]any)[0].(map[string]any)
	track := clip["tracks"].([]any)[0].(map[string]any)
	track["rotation"] = []any{map[string]any{"t": 5.0, "v": []any{0, 0, 0}}}
	diags, err := validate(t, ir)
	requireCode(t, diags, err, CodeOutOfRange)
}

func TestValidateRejectsSchemaViolations(t *testing.T) {
	cases := map[string]func(map[string]any){
		"unknown property": func(ir map[string]any) { ir["surprise"] = 1 },
		"bad enum": func(ir map[string]any) {
			ir["clips"].([]any)[0].(map[string]any)["loop"] = "sometimes"
		},
		"bad media type": func(ir map[string]any) {
			ir["resources"].([]any)[0].(map[string]any)["mediaType"] = "image/webp"
		},
		"missing required": func(ir map[string]any) { delete(ir, "resources") },
		"wheel action without clip": func(ir map[string]any) {
			menu := ir["roulette"].(map[string]any)["menus"].([]any)[0].(map[string]any)
			item := menu["items"].([]any)[0].(map[string]any)
			item["action"] = map[string]any{"kind": "play"}
		},
		"too many skeletons": func(ir map[string]any) {
			// 1025 个骨骼超过 schema maxItems。
			var bones []any
			for i := 0; i < 1025; i++ {
				bones = append(bones, map[string]any{"id": "b" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+(i/676)%26)), "pivot": []any{0, 0, 0}})
			}
			ir["scene"].(map[string]any)["skeletons"] = bones
		},
	}
	for name, mutate := range cases {
		ir := validIR()
		mutate(ir)
		diags, err := validate(t, ir)
		if err == nil {
			t.Fatalf("%s: Validate = nil error (diags %+v)", name, diags)
		}
		if len(diags) == 0 {
			t.Fatalf("%s: no diagnostics returned", name)
		}
	}
}

func TestValidateRejectsInvalidJSON(t *testing.T) {
	diags, err := NewValidator().Validate([]byte("{not json"))
	requireCode(t, diags, err, CodeSchemaInvalid)
}

// 校验失败必须映射成可用于 422 的领域验证错误。
func TestValidateErrorIsDomainValidation(t *testing.T) {
	ir := validIR()
	ir["schema"] = "nope"
	_, err := validate(t, ir)
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("error = %v, want domain.ErrValidation", err)
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || len(ve.Fields) == 0 {
		t.Fatalf("error = %v, want field-level details", err)
	}
}

func TestValidateRejectsTrailingClosingToken(t *testing.T) {
	raw, err := json.Marshal(validIR())
	if err != nil {
		t.Fatalf("marshal valid IR: %v", err)
	}
	for _, suffix := range []string{" ]", " }", " {}"} {
		diags, err := NewValidator().Validate(append(append([]byte(nil), raw...), suffix...))
		requireCode(t, diags, err, CodeSchemaInvalid)
	}
}

func TestTruncatePreservesValidUTF8(t *testing.T) {
	got := truncate("中文报错信息很长很长", 7)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("missing ellipsis: %q", got)
	}
	for i := 0; i < len(got); {
		r, sz := utf8.DecodeRuneInString(got[i:])
		if r == utf8.RuneError && sz == 1 {
			t.Fatalf("truncate produced invalid UTF-8: %q", got)
		}
		i += sz
	}
}
