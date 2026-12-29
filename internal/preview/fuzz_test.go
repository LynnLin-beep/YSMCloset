package preview

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
)

// 本文件把"不可信模型文件 → 解析 → IR"整条链路交给 fuzz。
//
// 为什么必须端到端：`formats.LoadModel` 与 `preview.Normalize` 各自有上限（骨骼/立方体/
// 菜单条数），但它们的**组合**才是生产路径（worker 解码后立刻 IR 归一）。任何一侧漏掉
// 一个越界检查，另一端就会拿到一个越界值去索引数组——作业循环的 recover 会把它变成
// "这个模型永远失败"，错误是 `index out of range`。
//
// 断言只有一条：**不 panic**。产出为空/报错都是合法的（畸形输入本来就该被拒）。

const fuzzValidGeometry = `{
  "format_version": "1.12.0",
  "minecraft:geometry": [{
    "description": {"identifier": "geometry.fuzz", "texture_width": 64, "texture_height": 64},
    "bones": [
      {"name": "root", "pivot": [0, 0, 0]},
      {"name": "arm", "parent": "root", "pivot": [1, 2, 3],
       "cubes": [{"origin": [0, 0, 0], "size": [1, 1, 1], "uv": [0, 0]}]}
    ]
  }]
}`

const fuzzValidAnimation = `{
  "format_version": "1.8.0",
  "animations": {
    "animation.fuzz.idle": {"animation_length": 1.0, "loop": true,
      "bones": {"arm": {"rotation": {"0.0": [0, 0, 0], "1.0": [0, 15, 0]}}}}
  }
}`

var fuzzPNG = sync.OnceValue(func() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for x := 0; x < 2; x++ {
		for y := 0; y < 2; y++ {
			img.Set(x, y, color.RGBA{R: 0x80, G: 0x40, B: 0x20, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
})

func fuzzModelDir(t *testing.T, geometry, animation string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string][]byte{
		"geometry.json":  []byte(geometry),
		"animation.json": []byte(animation),
		"texture.png":    fuzzPNG(),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// FuzzNormalizePipeline 让 geometry.json 与 animation.json 同时接受 fuzz。
func FuzzNormalizePipeline(f *testing.F) {
	f.Add(fuzzValidGeometry, fuzzValidAnimation)
	f.Add(`{}`, `{}`)
	f.Add(`{"minecraft:geometry":[{"description":{},"bones":[]}]}`, `{"animations":{}}`)
	f.Add(`{"minecraft:geometry":[{"description":{"texture_width":0,"texture_height":0},"bones":[{"name":"a","parent":"b"},{"name":"b","parent":"a"}]}]}`,
		`{"animations":{"a":{"bones":{"a":{"rotation":{"0":[0,0,0]}}}}}}`)
	f.Add(`{"minecraft:geometry":[{"description":{},"bones":[{"name":"a","cubes":[{"origin":[1e18,1e18,1e18],"size":[-1e18,0,0],"uv":[9e18,0]}]}]}]}`,
		`{"animations":{"a":{"animation_length":1e300,"bones":{"a":{"rotation":{"1e300":[1e300,0,0]}}}}}}`)

	f.Fuzz(func(t *testing.T, geometry, animation string) {
		dir := fuzzModelDir(t, geometry, animation)
		m, err := formats.LoadModel(context.Background(),
			formats.SourceSnapshot{Path: dir, Kind: domain.FileDir}, formats.DefaultLimits())
		if err != nil || m == nil {
			return
		}
		raw, err := Normalize(m, IDs{ModelID: "mdl_fuzz", RevisionID: "rev_fuzz"})
		if err != nil || len(raw) == 0 {
			return
		}
		// 产出的 IR 必须是合法 JSON（下游会按 schema 校验，这里只保证没写坏）。
		var probe map[string]any
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("Normalize 产出了非法 JSON：%v", err)
		}
	})
}
