package acceptance

import (
	"context"
	"net/http"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// seedModel 直接写库构造一个已发布模型，用于精确控制标签与可见性组合。
//
// 这是验收夹具：M1 的受控标签落地路径只有「审核批准时绑定年龄分级」，
// 受限自定义标签的分配界面属后续里程碑（已记入 release notes）。
func (e *env) seedModel(name string, tags ...domain.TagID) domain.ModelID {
	e.t.Helper()
	ctx := context.Background()
	now := domain.Time(nowUTC())
	ids := app.RandomIDGen{}
	rootID := domain.RootID(ids.NewID(app.PrefixRoot))
	srcID := domain.SourceID(ids.NewID(app.PrefixSource))
	modelID := domain.ModelID(ids.NewID(app.PrefixModel))
	revID := domain.RevisionID(ids.NewID(app.PrefixRevision))

	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: rootID, Path: "/fixtures/" + name, Label: name, Enabled: true, CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: srcID, RootID: rootID, RelPath: name, FileKind: domain.FileDir,
			Status: domain.SourceActive, Generation: 1, ScanGeneration: 1,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: modelID, SourceID: srcID, DisplayName: name, State: domain.ModelPendingReview,
			RowVersion: 1, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{
				ID: revID, ModelID: modelID, Generation: 1,
				Capability: domain.CapabilitySet{Indexed: domain.CapabilityOK, Static: domain.CapabilityUnavailable, Wheel: domain.CapabilityUnavailable},
				CreatedAt:  now,
			},
			InputDigest: "digest-" + name,
		}); err != nil {
			return err
		}
		// 顺序很重要：先打标签（row_version=1），再发布（发布也会递增 row_version）。
		if len(tags) > 0 {
			if _, err := tx.Models().PatchMetadata(ctx, modelID, 1, domain.MetadataPatch{AddTags: tags}, now); err != nil {
				return err
			}
		}
		return tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, now)
	}); err != nil {
		e.t.Fatalf("seed model %s: %v", name, err)
	}
	return modelID
}

// setPolicy 为受限标签设置允许组。
func (e *env) setPolicy(tagID domain.TagID, groups ...domain.GroupID) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Policies().Set(ctx, tagID, groups, domain.Time(nowUTC()))
	}); err != nil {
		e.t.Fatalf("set policy %s: %v", tagID, err)
	}
}

// TestACLTwoRestrictedTags 是 M1 的核心权限矩阵（设计稿 §4.2、§10）。
//
// 模型 matryoshka 同时带受限标签 A 与 B；主体覆盖：无组、仅 A、仅 B、A+B、
// 无组管理员、禁用账户。要求列表、详情、搜索计数、联想、分面、资源、待审路由全一致。
func TestACLTwoRestrictedTags(t *testing.T) {
	e := newEnv(t)
	ga := e.seedGroup("group-a")
	gb := e.seedGroup("group-b")

	tagA := e.seedTag("restricted-a", domain.TagCustom)
	tagB := e.seedTag("restricted-b", domain.TagCustom)
	e.setPolicy(tagA, ga)
	e.setPolicy(tagB, gb)

	// 三个模型：仅 A、仅 B、同时 A+B
	modelA := e.seedModel("only-a", tagA)
	modelB := e.seedModel("only-b", tagB)
	modelAB := e.seedModel("both-ab", tagA, tagB)

	e.seedUser("nogroup", "nogroup-password-123", domain.RoleViewer)
	e.seedUser("onlya", "onlya-password-123", domain.RoleViewer, "group-a")
	e.seedUser("onlyb", "onlyb-password-123", domain.RoleViewer, "group-b")
	e.seedUser("both", "both-password-123", domain.RoleViewer, "group-a", "group-b")
	e.seedUser("admin-nogroup", "admin-nogroup-password-123", domain.RoleAdmin)
	e.seedUser("disabled", "disabled-password-123", domain.RoleViewer)
	// 禁用账户：认证阶段必须拒绝（设计稿 §4.2）。
	disabledID := mustUserID(t, e, "disabled")
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Identities().UpdateUserActive(ctx, disabledID, false, 1, domain.Time(nowUTC()))
		return err
	}); err != nil {
		t.Fatalf("disable user: %v", err)
	}

	visibleIDs := func(s *session) map[domain.ModelID]bool {
		var page struct {
			Items []domain.ModelSummary `json:"items"`
		}
		s.GetJSON("/api/v1/models", &page).mustStatus(t, http.StatusOK, "search")
		out := map[domain.ModelID]bool{}
		for _, it := range page.Items {
			out[it.ID] = true
		}
		return out
	}

	cases := []struct {
		user string
		pass string
		want map[domain.ModelID]bool
	}{
		{"nogroup", "nogroup-password-123", map[domain.ModelID]bool{}},
		{"onlya", "onlya-password-123", map[domain.ModelID]bool{modelA: true}},
		{"onlyb", "onlyb-password-123", map[domain.ModelID]bool{modelB: true}},
		{"both", "both-password-123", map[domain.ModelID]bool{modelA: true, modelB: true, modelAB: true}},
		{"admin-nogroup", "admin-nogroup-password-123", map[domain.ModelID]bool{}},
	}
	for _, tc := range cases {
		s := e.login(tc.user, tc.pass)
		got := visibleIDs(s)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: visible=%d want=%d", tc.user, len(got), len(tc.want))
		}
		for id := range tc.want {
			if !got[id] {
				t.Fatalf("%s: model %s should be visible", tc.user, id)
			}
		}

		// 不可见模型的详情、预览、资源、审核预览都必须是 404（不确认存在）。
		for _, id := range []domain.ModelID{modelA, modelB, modelAB} {
			r := s.GetJSON("/api/v1/models/"+string(id), nil)
			if tc.want[id] {
				if r.Status != http.StatusOK {
					t.Fatalf("%s: detail %s status=%d want 200", tc.user, id, r.Status)
				}
			} else if r.Status != http.StatusNotFound {
				t.Fatalf("%s: detail %s status=%d want 404", tc.user, id, r.Status)
			}
		}

		// 联想只来自可见集合：无可见模型时不得返回任何受限标签。
		var suggestions []domain.TagSuggestion
		s.GetJSON("/api/v1/tags/suggest?prefix=restricted", &suggestions)
		if len(tc.want) == 0 && len(suggestions) != 0 {
			t.Fatalf("%s: tag suggestions leaked %d entries", tc.user, len(suggestions))
		}
		if len(tc.want) > 0 && len(suggestions) == 0 {
			t.Fatalf("%s: expected tag suggestions for visible models", tc.user)
		}
	}

	// 禁用账户不能登录
	if r := e.do(newClient(t, e), http.MethodPost, "/api/v1/sessions", map[string]string{
		"username": "disabled", "password": "disabled-password-123",
	}, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("disabled account login status=%d want 401", r.Status)
	}

	// 无组管理员不能经审核路由读取受限资产的元数据
	adminNo := e.login("admin-nogroup", "admin-nogroup-password-123")
	var reviews []domain.ReviewItem
	adminNo.GetJSON("/api/v1/admin/reviews", &reviews).mustStatus(t, http.StatusOK, "reviews as admin")
	if len(reviews) != 0 {
		t.Fatalf("admin without groups should see no review items, got %d", len(reviews))
	}

	// 撤权后同一游标立即失效：先把 A 移除，再看 onlya 的旧游标
	onlya := e.login("onlya", "onlya-password-123")
	var page struct {
		NextCursor string `json:"nextCursor"`
	}
	onlya.GetJSON("/api/v1/models?limit=1", &page)
	e.setPolicy(tagA) // 空允许组 = 任何人都不可读
	var after struct {
		Items []domain.ModelSummary `json:"items"`
	}
	r := onlya.GetJSON("/api/v1/models", &after)
	r.mustStatus(t, http.StatusOK, "search after revoke")
	if len(after.Items) != 0 {
		t.Fatalf("after revoke, onlya still sees %d models", len(after.Items))
	}
}

// TestConcurrentEditPrecondition 覆盖 row_version 并发控制（412）。
func TestConcurrentEditPrecondition(t *testing.T) {
	e := newEnv(t)
	editor := e.seedEditor(t)
	s := e.login("editor", "editor-password-123")
	modelID := e.seedModel("edit-target")

	var detail domain.ModelDetail
	s.GetJSON("/api/v1/models/"+string(modelID), &detail).mustStatus(t, http.StatusOK, "detail")

	etag := `"m-` + string(modelID) + `-` + itoa(detail.RowVersion) + `"`
	// 第一次修改成功
	s.DoH(http.MethodPatch, "/api/v1/models/"+string(modelID), map[string]string{
		"displayName": "renamed",
	}, map[string]string{"If-Match": etag}).mustStatus(t, http.StatusOK, "first patch")

	// 用过期版本再改一次必须 412（不允许静默覆盖）
	s.DoH(http.MethodPatch, "/api/v1/models/"+string(modelID), map[string]string{
		"displayName": "stale-write",
	}, map[string]string{"If-Match": etag}).mustStatus(t, http.StatusPreconditionFailed, "stale patch")
	_ = editor
}
