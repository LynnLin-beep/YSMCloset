package formats

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 解码是**不可信输入的入口**：`.ysm` / `.zip` / 目录里的一切都由第三方提供。
// 这两条 fuzz 目标盯的是"任意文本进 JSON 解析器/索引算术，是否会 panic"。
//
// 为什么值得：作业循环里有 recover（internal/jobs/worker.go），所以 panic 不会带走进程，
// 但会让该模型**永远**停在"作业失败"，而且是驱动层的原文——没有人能从"index out of range"
// 里看出是哪个字段。更糟的是若将来有人把 recover 去掉，一条畸形文件就能杀掉 worker。

const (
	validGeometry = `{
  "format_version": "1.12.0",
  "minecraft:geometry": [{
    "description": {"identifier": "geometry.fuzz", "texture_width": 64, "texture_height": 64},
    "bones": [
      {"name": "root", "pivot": [0, 0, 0]},
      {"name": "arm", "parent": "root", "pivot": [2, 10, 0],
       "cubes": [{"origin": [-4, 8, -2], "size": [8, 8, 4], "uv": [0, 0]}]}
    ]
  }]
}`

	validAnimation = `{
  "format_version": "1.8.0",
  "animations": {
    "animation.fuzz.idle": {"animation_length": 2.0, "loop": true,
      "bones": {"arm": {"rotation": {"0.0": [0, 0, 0], "1.0": [0, 45, 0]}}}}
  }
}`
)

var tinyPNG = sync.OnceValue(func() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for x := 0; x < 2; x++ {
		for y := 0; y < 2; y++ {
			img.Set(x, y, color.RGBA{R: 0xff, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
})

// writeModelDir 落一个"除 geometry.json 外都合法"的模型目录。
func writeModelDir(t *testing.T, geometry, animation []byte) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"geometry.json":  geometry,
		"animation.json": animation,
		"texture.png":    tinyPNG(),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// FuzzLoadModelGeometry 让 geometry.json 的每一个字节都可被 fuzz 改写。
func FuzzLoadModelGeometry(f *testing.F) {
	for _, seed := range []string{
		validGeometry,
		`{}`,
		`{"format_version":"1.12.0","minecraft:geometry":[]}`,
		`{"format_version":"1.12.0","minecraft:geometry":[{"description":{"texture_width":-1,"texture_height":0},"bones":[]}]}`,
		`{"format_version":"1.12.0","minecraft:geometry":[{"description":{},"bones":[{"name":"a","parent":"a"}]}]}`,
		`{"format_version":"1.12.0","minecraft:geometry":[{"description":{},"bones":[{"name":"a","cubes":[{"origin":[1e308,0,0],"size":[0,0,0],"uv":[0,0]}]}]}]}`,
		`{"format_version":"1.12.0","minecraft:geometry":[{"description":{},"bones":[{"name":"a","cubes":[{"origin":[],"size":[],"uv":[]}]}]}]}`,
		`null`,
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, geometry string) {
		dir := writeModelDir(t, []byte(geometry), []byte(validAnimation))
		_, _ = LoadModel(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	})
}

// FuzzLoadModelAnimation 让 animation.json 的每一个字节都可被 fuzz 改写
// （时间键解析、循环标记、按骨骼合轨都在这里）。
func FuzzLoadModelAnimation(f *testing.F) {
	for _, seed := range []string{
		validAnimation,
		`{}`,
		`{"animations":{}}`,
		`{"animations":{"a":{"animation_length":-1,"bones":{}}}}`,
		`{"animations":{"a":{"animation_length":1,"loop":"query.anim_time>0","bones":{"b":{"rotation":{"not-a-time":[0,0,0]}}}}}}`,
		`{"animations":{"a":{"bones":{"b":{"rotation":{"1.0":[1e400,0,0]}}}}}}`,
		`{"animations":null}`,
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, animation string) {
		dir := writeModelDir(t, []byte(validGeometry), []byte(animation))
		_, _ = LoadModel(context.Background(), SourceSnapshot{Path: dir, Kind: domain.FileDir}, DefaultLimits())
	})
}
