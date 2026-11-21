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

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// TestEnsurePatchableMatchesEditorPredicate 角色 × 可见性矩阵。
//
// 交叉校验 Authorizer.Editable：可见时它必须恰好等于 p.IsEditor()（生产实现
// wire.authorizer.Editable 就是 `p.IsEditor() && Visible(...)`）。两套口径一旦分叉，
// 同一请求在 app 与 catalog 两侧会得到不同结论，这里立刻红。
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
				ta := seedOneModel(t)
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

				if want := visible && role.p.IsEditor(); editable != want {
					t.Fatalf("Authorizer.Editable = %v, want %v（可见=%v role=%s）：403 谓词已经与端口分叉",
						editable, want, visible, role.p.Role)
				}
				switch {
				case !visible:
					// 不可见 = 不存在：即便角色是 admin 也不能先报 403（不泄露存在性）。
					if !errors.Is(gotErr, domain.ErrNotFound) {
						t.Fatalf("err = %v, want domain.ErrNotFound（不可见先于越权）", gotErr)
					}
				case !role.p.IsEditor():
					if !errors.Is(gotErr, domain.ErrForbidden) {
						t.Fatalf("err = %v, want domain.ErrForbidden（viewer 不能编辑）", gotErr)
					}
				default:
					if gotErr != nil {
						t.Fatalf("err = %v, want nil（editor/admin 在可见模型上应放行到后续判定）", gotErr)
					}
				}
			})
		}
	}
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
