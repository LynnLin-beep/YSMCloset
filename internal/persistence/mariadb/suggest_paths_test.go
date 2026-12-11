package mariadb

// 联想的两条路径必须逐字段相等：物化路（可见头 + 被挡头的组代表）与现算路
// （visibleSetSQL 收敛）。
//
// 为什么必须有这条对照：联想的数字是"每组计一次"，而物化路换掉了"谁的代表"的算法。
// 只在形状上断言（比如"出现 is_group_head")证明不了数字对，必须拿现算当**预言机**逐条比。
// 覆盖三种前缀：ASCII 前缀、CJK 前缀、无命中；以及带/不带类型过滤。

import (
	"context"
	"strings"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

func TestSuggestMaterializedMatchesCollapsed(t *testing.T) {
	f := newHeadFixture(t)
	vis := f.vis()

	prefixes := []string{"", "a", "al", "ア", "zzz"}
	typeFilters := [][]domain.TagType{nil, {domain.TagAuthor}}
	for _, prefix := range prefixes {
		for _, types := range typeFilters {
			t.Run(prefix+"/"+strings.Join(tagTypeNames(types), ","), func(t *testing.T) {
				var mat, ref []domain.TagSuggestion
				if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
					repo := atx.Models().(*modelRepo)
					repo.noGroupHead = false
					var err error
					mat, err = repo.suggestVisible(ctx, vis, prefix, types, 10, true)
					if err != nil {
						return err
					}
					repo.noGroupHead = true // 现算路（预言机）
					ref, err = repo.suggestVisible(ctx, vis, prefix, types, 10, true)
					return err
				}); err != nil {
					t.Fatalf("suggest: %v", err)
				}
				if len(mat) != len(ref) {
					t.Fatalf("条数不等：物化 %d / 现算 %d\n物化=%v\n现算=%v", len(mat), len(ref), mat, ref)
				}
				for i := range mat {
					if mat[i] != ref[i] {
						t.Fatalf("第 %d 条不等：物化 %+v / 现算 %+v", i, mat[i], ref[i])
					}
				}
			})
		}
	}
}

func tagTypeNames(types []domain.TagType) []string {
	out := make([]string, len(types))
	for i, t := range types {
		out[i] = string(t)
	}
	return out
}
