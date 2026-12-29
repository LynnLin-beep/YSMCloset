package mariadb

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestVisibleClauseRejectsEmptyGroupSetWithoutEmptyInList 锁定「无组主体」生成的谓词形状。
//
// 断言只看**语义不变量**，不锁 SQL 拼写：谓词必须引用 tag_policies（受限标签来源）、
// 必须是取反形式（只有受限标签的模型会被排除）、且绝不能出现空 IN 列表（MariaDB 语法错误）。
// 2026-11-20 性能基线把形状从 `NOT EXISTS(...)` 改成了 `m.id NOT IN (...)`
// （不相关子查询，见 restrictedClause 的注释），语义未变，因此这里接受两种取反写法。
func TestVisibleClauseRejectsEmptyGroupSetWithoutEmptyInList(t *testing.T) {
	clause, args := visibleClause(domain.VisibilityFilter{UserID: "u"})
	if len(args) != 0 {
		t.Fatalf("args = %v, want none for a group-less user", args)
	}
	if strings.Contains(strings.Join(strings.Fields(clause), " "), "IN ()") {
		t.Fatalf("clause has an empty IN list: %s", clause)
	}
	flat := strings.Join(strings.Fields(clause), " ")
	if !strings.Contains(flat, "NOT IN") && !strings.Contains(flat, "NOT EXISTS") {
		t.Fatalf("clause is not a negated (default-deny) form: %s", clause)
	}
	for _, want := range []string{"m.state = 'published'", "s.status = 'active'", "tag_policies"} {
		if !strings.Contains(clause, want) {
			t.Fatalf("clause missing %q: %s", want, clause)
		}
	}
}

func TestVisibleClauseBindsGroupsOncePerGroup(t *testing.T) {
	vis := domain.VisibilityFilter{UserID: "u", GroupIDs: []domain.GroupID{"g1", "g2"}}
	clause, args := visibleClause(vis)
	if len(args) != 2 || args[0] != "g1" || args[1] != "g2" {
		t.Fatalf("args = %v, want [g1 g2]", args)
	}
	if strings.Count(clause, "?") != len(args) {
		t.Fatalf("clause placeholders = %d, args = %d", strings.Count(clause, "?"), len(args))
	}
}

// TestVisibilityMatrix 覆盖设计稿 §10 的权限矩阵：无组 / 仅 A / 仅 B / A+B / 空允许集。
func TestVisibilityMatrix(t *testing.T) {
	f := newFixture(t)

	for _, tc := range []struct {
		name   string
		groups []domain.GroupID
		want   []domain.ModelID
	}{
		{
			name:   "no groups: only unrestricted models",
			groups: nil,
			want:   []domain.ModelID{f.modelNone},
		},
		{
			name:   "group A: restricted tags of B stay hidden",
			groups: []domain.GroupID{f.groupA},
			want:   []domain.ModelID{f.modelNone, f.modelA},
		},
		{
			name:   "group B: restricted tags of A stay hidden",
			groups: []domain.GroupID{f.groupB},
			want:   []domain.ModelID{f.modelNone, f.modelB},
		},
		{
			name:   "groups A+B: model with both restricted tags needs both",
			groups: []domain.GroupID{f.groupA, f.groupB},
			want:   []domain.ModelID{f.modelNone, f.modelA, f.modelB, f.modelAB},
		},
		{
			// 空允许集：即使模型没有其他受限标签，也对所有人不可见。
			name:   "empty allow set is unreadable for everyone",
			groups: []domain.GroupID{f.groupA, f.groupB},
			want:   []domain.ModelID{f.modelNone, f.modelA, f.modelB, f.modelAB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertIDs(t, f.visibleIDs(t, f.vis(tc.groups...)), tc.want...)
		})
	}

	if got := f.visibleIDs(t, f.vis()); contains(got, f.modelC) {
		t.Fatalf("empty-allow-set model %s leaked to group-less viewer", f.modelC)
	}
	if got := f.visibleIDs(t, f.vis(f.groupA, f.groupB)); contains(got, f.modelC) {
		t.Fatalf("empty-allow-set model %s leaked to A+B viewer", f.modelC)
	}
	if got := f.visibleIDs(t, f.vis(f.groupA, f.groupB)); contains(got, f.modelPending) {
		t.Fatalf("pending model %s leaked into the visible set", f.modelPending)
	}
	if got := f.visibleIDs(t, f.vis(f.groupA, f.groupB)); contains(got, f.modelInactive) {
		t.Fatalf("model %s with a missing source leaked into the visible set", f.modelInactive)
	}
}

func TestCountVisibleWithTag(t *testing.T) {
	f := newFixture(t)

	for _, tc := range []struct {
		name string
		vis  domain.VisibilityFilter
		tag  domain.TagID
		want int
	}{
		{"no groups sees no restricted model", f.vis(), f.tagA, 0},
		// 组 A 只能看到 model-a：model-ab 同时受 tagB 限制，model-inactive 来源已 missing。
		{"group A counts only models it may read", f.vis(f.groupA), f.tagA, 1},
		{"group A cannot count tag of B", f.vis(f.groupA), f.tagB, 0},
		{"group B counts its own models", f.vis(f.groupB), f.tagB, 1},
		{"A+B counts both", f.vis(f.groupA, f.groupB), f.tagB, 2},
		{"A+B counts tag A too", f.vis(f.groupA, f.groupB), f.tagA, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got int
			err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
				var err error
				got, err = tx.Models().CountVisibleWithTag(ctx, tc.vis, tc.tag)
				return err
			})
			if err != nil {
				t.Fatalf("CountVisibleWithTag: %v", err)
			}
			if got != tc.want {
				t.Fatalf("count = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestPolicyChangeTakesEffectImmediately 验证策略收紧/放开后新事务立即按新谓词判定
// （可见集没有缓存，代次只用于游标失效）。
func TestPolicyChangeTakesEffectImmediately(t *testing.T) {
	f := newFixture(t)

	before := f.visibleIDs(t, f.vis(f.groupA))
	if !contains(before, f.modelA) {
		t.Fatalf("group A cannot see its model: %v", before)
	}

	// 收紧：允许集改为空（谁都不可读）。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Policies().Set(ctx, f.tagA, nil, testNow)
	}); err != nil {
		t.Fatalf("tighten policy: %v", err)
	}
	after := f.visibleIDs(t, f.vis(f.groupA))
	if contains(after, f.modelA) {
		t.Fatalf("model %s still visible after the policy allowed set became empty: %v", f.modelA, after)
	}

	// 放开：删除策略 ⇒ 该标签不再受限 ⇒ 所有人都可见。
	if err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		return tx.Policies().Delete(ctx, f.tagA)
	}); err != nil {
		t.Fatalf("delete policy: %v", err)
	}
	open := f.visibleIDs(t, f.vis())
	if !contains(open, f.modelA) {
		t.Fatalf("model %s not visible after the policy was removed: %v", f.modelA, open)
	}
}

// TestDetailHidesInvisibleAndMissing 验证「不可见」与「不存在」对外一致。
func TestDetailHidesInvisibleAndMissing(t *testing.T) {
	f := newFixture(t)

	err := withTx(t, f.db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Models().Detail(ctx, f.vis(), f.modelA); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("detail of hidden model err = %v, want ErrNotFound", err)
		}
		_, err := tx.Models().Detail(ctx, f.vis(), "model-missing")
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("detail of missing model err = %v, want ErrNotFound", err)
	}
}
