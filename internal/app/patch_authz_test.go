package app

// 本文件钉住 PATCH 前置判定（ensurePatchable）的两条授权规则：
//   - 403 用 p.IsEditor()，与 catalog.Patch 逐字同谓词（否则 app 放行、catalog 拒绝 → 500）；
//   - 可见性仍走 Authorizer.Visible（不可见 = 不存在，404 先于 403）。
//
// 为什么需要矩阵而不是一两条用例：角色 × 可见性共 6 种组合，单条用例只覆盖"越权被拒"，
// 覆盖不到"editor 在不可见模型上必须 404 而不是 403"这种顺序问题。

import (
	"context"
	"errors"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestEnsurePatchableMatchesEditorPredicate 角色 × 可见性矩阵。
//
// 授权假件的 Editable 在这里**故意与 p.IsEditor() 分叉**（见 fakeAuthorizer.divergentEditable）：
// 生产实现里 Editable 就是 `p.IsEditor() && Visible(...)`，两条口径永远一致，用例因此
// 钉不住被测代码——把 ensurePatchable 改回 Authorizer.Editable 也照样绿。分叉之后：
// 可见的 viewer 从 Editable 拿到 true（放行）、可见的 editor 拿到 false（拒绝），
// 只有实现真的用 p.IsEditor() 才能得到下面期望的 403/放行组合。
func TestEnsurePatchableMatchesEditorPredicate(t *testing.T) {
	roles := []struct {
		name string
		p    domain.Principal
	}{
		{"viewer", userRegular},
		{"editor", userEditor},
		{"admin", userAdmin},
	}
	for _, role := range roles {
		for _, visible := range []bool{true, false} {
			name := role.name + "/visible"
			if !visible {
				name = role.name + "/invisible"
			}
			t.Run(name, func(t *testing.T) {
				ta := seedOneModelDivergingEditable(t)
				if !visible {
					// 受限标签只授权给别的组 → 当前主体不可见。
					ta.models.byID["mdl-1"].restricted = true
					ta.models.byID["mdl-1"].allowedGroups = []domain.GroupID{"grp-other"}
				}
				ctx := t.Context()

				var gotErr error
				var editable bool
				if err := ta.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
					gotErr = ta.ensurePatchable(ctx, tx, role.p, "mdl-1", 3)
					m, err := tx.Models().Get(ctx, "mdl-1")
					if err != nil {
						return err
					}
					editable, err = ta.authorizer.Editable(ctx, tx, role.p, m)
					return err
				}); err != nil {
					t.Fatalf("tx: %v", err)
				}

				// 先证明假件确实分叉了：否则后面的断言又变成"用假件的口径验实现的口径"。
				if want := !(visible && role.p.IsEditor()); editable != want {
					t.Fatalf("Authorizer.Editable = %v, want %v（可见=%v role=%s）：分叉假件没生效",
						editable, want, visible, role.p.Role)
				}
				switch {
				case !visible:
					// 不可见 = 不存在：即便角色是 admin 也不能先报 403（不泄露存在性）。
					if !errors.Is(gotErr, domain.ErrNotFound) {
						t.Fatalf("err = %v, want domain.ErrNotFound（不可见先于越权）", gotErr)
					}
				case !role.p.IsEditor():
					// 可见 viewer：Editable 说"可编辑"，实现必须按 p.IsEditor() 拒绝。
					if !errors.Is(gotErr, domain.ErrForbidden) {
						t.Fatalf("err = %v, want domain.ErrForbidden（viewer 不能编辑；Editable=%v 说明实现可能错用了它）", gotErr, editable)
					}
				default:
					// 可见 editor/admin：Editable 说"不可编辑"，实现必须按 p.IsEditor() 放行。
					if gotErr != nil {
						t.Fatalf("err = %v, want nil（editor/admin 在可见模型上应放行到后续判定；Editable=%v 说明实现可能错用了它）", gotErr, editable)
					}
				}
			})
		}
	}
}

// seedOneModelDivergingEditable 与 seedOneModel 相同，但授权假件的 Editable 与
// p.IsEditor() 故意分叉（见 fakeAuthorizer.divergentEditable）。
func seedOneModelDivergingEditable(t *testing.T) *testApp {
	t.Helper()
	ta := newTestAppWith(t, func(a *fakeAuthorizer) { a.divergentEditable = true })
	ta.models.add(&fakeModel{
		id: "mdl-1", displayName: "Miku 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 3,
	})
	return ta
}

// TestEnsurePatchableTreatsNilModelAsNotFound 防御 Models.Get 返回 (nil, nil)。
//
// 端口契约是"不存在返回 ErrNotFound"，但用例层不该把 nil 解引用变成 500：
// 对外的正确形状仍然是 404（不可见/不存在同形）。
func TestEnsurePatchableTreatsNilModelAsNotFound(t *testing.T) {
	ta := seedOneModel(t)
	ta.models.nilGet = map[domain.ModelID]bool{"mdl-1": true}
	ctx := t.Context()

	var gotErr error
	if err := ta.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		gotErr = ta.ensurePatchable(ctx, tx, userEditor, "mdl-1", 3)
		return nil
	}); err != nil {
		t.Fatalf("tx: %v", err)
	}
	if !errors.Is(gotErr, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound（(nil,nil) 必须按不存在处理，不能解引用）", gotErr)
	}
}
