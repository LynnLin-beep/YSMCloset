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
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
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

// TestSuggestMaterializedMatchesCollapsedWithCorrections 覆盖回退集 H 非空时的联想等价性：
//   - 头可见但非头成员不可见（受限标签 / 非 published 状态）：组进入 H，但代表仍是全局头，
//     物化路径不得在 headCounts 与 fixCounts 中对同一组重复计数；
//   - 头被受限标签挡住、次高版本替补为代表：原头专属标签不出现，替补专属标签计 1；
//   - 全组不可见：该组不贡献任何计数。
func TestSuggestMaterializedMatchesCollapsedWithCorrections(t *testing.T) {
	assertSuggestSame := func(t *testing.T, db *DB, vis domain.VisibilityFilter, prefixes []string, typeFilters [][]domain.TagType) map[string][]domain.TagSuggestion {
		t.Helper()
		results := make(map[string][]domain.TagSuggestion, len(prefixes)*len(typeFilters))
		for _, prefix := range prefixes {
			for _, types := range typeFilters {
				key := prefix + "/" + strings.Join(tagTypeNames(types), ",")
				t.Run(key, func(t *testing.T) {
					var mat, ref []domain.TagSuggestion
					if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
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
					results[key] = mat
				})
			}
		}
		return results
	}

	findSuggestionCount := func(list []domain.TagSuggestion, id domain.TagID) int {
		for _, s := range list {
			if s.TagID == id {
				return s.Count
			}
		}
		return 0
	}

	t.Run("头可见但非头受限不重复计数", func(t *testing.T) {
		f := newHeadFixture(t)
		// a-1.0（非头）挂受限标签，头 a-1.10 仍可见；组 head-a 进入 H，但代表仍是 a-1.10。
		restrictModels(t, f, "a-1.0")
		blocked := f.vis()
		blocked.GroupIDs = nil

		res := assertSuggestSame(t, f.db, blocked,
			[]string{"", "f", "fr", "zzz"},
			[][]domain.TagType{nil, {domain.TagCustom}},
		)
		// 4 个可见组（head-a/head-b/head-t/solo）均挂有 tagFree；修复前物化路会误算成 5。
		if got := findSuggestionCount(res["fr/"], f.tagFree); got != 4 {
			t.Fatalf("tagFree 计数 = %d, want 4（头可见且非头不可见时不得双倍计数）", got)
		}
	})

	t.Run("头可见但非头未发布不重复计数", func(t *testing.T) {
		f := newHeadFixture(t)
		if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
			return atx.Models().SetState(ctx, "a-1.0", domain.ModelPendingReview, nil, nil, testNow.Add(time.Hour))
		}); err != nil {
			t.Fatalf("set state: %v", err)
		}

		res := assertSuggestSame(t, f.db, f.vis(),
			[]string{"", "f", "fr"},
			[][]domain.TagType{nil, {domain.TagCustom}},
		)
		if got := findSuggestionCount(res["fr/"], f.tagFree); got != 4 {
			t.Fatalf("tagFree 计数 = %d, want 4（非头未发布时不得双倍计数）", got)
		}
	})

	t.Run("头受限由次高版本代表", func(t *testing.T) {
		f := newHeadFixture(t)
		const (
			tagHeadOnly   domain.TagID = "tag-head-only"
			tagBackupOnly domain.TagID = "tag-backup-only"
		)
		if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
			for _, tg := range []domain.Tag{
				{ID: tagHeadOnly, Type: domain.TagAuthor, Name: "HeadOnly", Canonical: "headonly"},
				{ID: tagBackupOnly, Type: domain.TagAuthor, Name: "BackupOnly", Canonical: "backuponly"},
			} {
				if err := atx.Tags().Create(ctx, tg); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("create tags: %v", err)
		}
		addTag := func(id domain.ModelID, tag domain.TagID) {
			var rv int64
			if err := f.db.sql.QueryRow(`SELECT row_version FROM models WHERE id = ?`, id).Scan(&rv); err != nil {
				t.Fatalf("read row_version of %s: %v", id, err)
			}
			if err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
				_, err := atx.Models().PatchMetadata(ctx, id, rv, domain.MetadataPatch{AddTags: []domain.TagID{tag}}, testNow.Add(time.Hour))
				return err
			}); err != nil {
				t.Fatalf("add tag %s to %s: %v", tag, id, err)
			}
		}
		addTag("a-1.10", tagHeadOnly)
		addTag("a-1.9", tagBackupOnly)
		// 挡住头 a-1.10，次高可见版本 a-1.9 成为组 head-a 的代表。
		restrictModels(t, f, "a-1.10")
		blocked := f.vis()
		blocked.GroupIDs = nil

		res := assertSuggestSame(t, f.db, blocked,
			[]string{"", "f", "head", "back"},
			[][]domain.TagType{nil, {domain.TagAuthor}},
		)
		if got := findSuggestionCount(res["head/"], tagHeadOnly); got != 0 {
			t.Fatalf("被挡头专属标签不应出现，实得 count=%d", got)
		}
		if got := findSuggestionCount(res["back/"], tagBackupOnly); got != 1 {
			t.Fatalf("替补代表专属标签计数 = %d, want 1", got)
		}
		if got := findSuggestionCount(res["f/"], f.tagFree); got != 4 {
			t.Fatalf("tagFree 计数 = %d, want 4", got)
		}
	})

	t.Run("全组受限不计入", func(t *testing.T) {
		f := newHeadFixture(t)
		restrictModels(t, f, "a-1.10", "a-1.9", "a-1.0")
		blocked := f.vis()
		blocked.GroupIDs = nil

		res := assertSuggestSame(t, f.db, blocked,
			[]string{"", "fr"},
			[][]domain.TagType{nil, {domain.TagCustom}},
		)
		if got := findSuggestionCount(res["fr/"], f.tagFree); got != 3 {
			t.Fatalf("全组受限后 tagFree 计数 = %d, want 3", got)
		}
	})
}
