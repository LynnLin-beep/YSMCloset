package ingest

import "testing"

// 分组用的名字必须是来源相对路径的**最后一段**。
//
// modelversion.Parse 传整串路径不会报错，但 "/" 不是版本分隔符：组键会把目录名
// 一起算进去，同一个模型只是放在不同目录里就会被拆成两个组（且没有任何报错）。
// 这条用例把"必须取末段"钉住。
func TestSourceBaseNameTakesLastSegment(t *testing.T) {
	cases := []struct {
		name    string
		relPath string
		want    string
	}{
		{"单段", "初音_未来_1.0", "初音_未来_1.0"},
		{"多段目录", "作品/角色/初音_未来_1.0", "初音_未来_1.0"},
		{"带扩展名", "pack/Miku_2.0.ysm", "Miku_2.0.ysm"},
		{"Windows 反斜杠", `pack\角色\Miku_2.0.ysm`, "Miku_2.0.ysm"},
	}
	for _, c := range cases {
		got, err := sourceBaseName(c.relPath)
		if err != nil {
			t.Fatalf("%s: sourceBaseName(%q): %v", c.name, c.relPath, err)
		}
		if got != c.want {
			t.Fatalf("%s: sourceBaseName(%q)=%q want %q", c.name, c.relPath, got, c.want)
		}
	}
}

// 取不到名字时必须报错（调用方据此不分组），不能返回空串当成"未命名模型"——
// 空组键在 AssignGroup 里是"解除归属"，静默返回空串会让这条失败路径看起来像成功。
func TestSourceBaseNameRejectsEmptyPath(t *testing.T) {
	for _, rel := range []string{"", "/"} {
		if got, err := sourceBaseName(rel); err == nil {
			t.Fatalf("sourceBaseName(%q)=%q want error", rel, got)
		}
	}
}
