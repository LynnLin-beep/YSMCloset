package search

import (
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// FuzzCodecDecode 把游标当成**敌意输入**：它来自 URL 查询串，任何人都能塞任意字节。
// 断言解码永不 panic、永不返回"部分成功"的游标；合法游标的往返必须精确。
func FuzzCodecDecode(f *testing.F) {
	codec := NewCodec()
	valid := codec.Encode(domain.CursorPosition{
		UpdatedAtMicro: 1733000000000000, ModelID: "mdl_1", FilterHash: "h",
		UserID: "u1", PolicyEpoch: 3, CatalogEpoch: 7,
	})
	f.Add(valid)
	f.Add("")
	f.Add("!!!not-base64!!!")
	f.Add("e30") // "{}" 的 base64
	f.Add("eyJ1c2VySWQiOiIiLCJtb2RlbElkIjoiIiwiaGFzaCI6IiJ9")
	f.Fuzz(func(t *testing.T, in string) {
		pos, err := codec.Decode(in)
		if err != nil {
			// 任何损坏都收敛成 ErrCursorStale（不泄漏解析细节）。
			if err != domain.ErrCursorStale {
				t.Fatalf("Decode(%q) 的错误不是 ErrCursorStale: %v", in, err)
			}
			return
		}
		// 成功的解码必须带齐三个绑定字段，否则调用方会拿到一个"谁都像"的位置。
		if pos.UserID == "" || pos.ModelID == "" || pos.FilterHash == "" {
			t.Fatalf("Decode(%q) 返回了缺绑定字段的位置: %+v", in, pos)
		}
		// 往返：再编码再解码必须一模一样。
		again, err := codec.Decode(codec.Encode(pos))
		if err != nil || again != pos {
			t.Fatalf("往返不一致：%+v → %+v (err=%v)", pos, again, err)
		}
	})
}
