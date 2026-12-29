package policy

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	groupA = "g-a"
	groupB = "g-b"

	tagAdult = "t-adult"
	tagGore  = "t-gore"
	tagPlain = "t-plain"
)

// ---- Resolve --------------------------------------------------------------

func TestResolveBuildsFilterFromGroupsAndEpochs(t *testing.T) {
	tx := newFakeTx()
	tx.identities.setGroups("u-viewer", groupA, groupB)

	filter, err := New(nil).Resolve(context.Background(), tx, viewer(groupA, groupB))
	if err != nil {
		t.Fatalf("Resolve() error = %v, want nil", err)
	}

	if filter.UserID != "u-viewer" {
		t.Errorf("UserID = %q, want u-viewer", filter.UserID)
	}
	if filter.Role != "viewer" {
		t.Errorf("Role = %q, want viewer", filter.Role)
	}
	if !reflect.DeepEqual(filter.GroupIDs, toGroupIDs([]string{groupA, groupB})) {
		t.Errorf("GroupIDs = %v, want [%s %s]", filter.GroupIDs, groupA, groupB)
	}
	if filter.PolicyEpoch != 3 {
		t.Errorf("PolicyEpoch = %d, want 3 (from settings)", filter.PolicyEpoch)
	}
	if filter.CatalogEpoch != 9 {
		t.Errorf("CatalogEpoch = %d, want 9 (from settings)", filter.CatalogEpoch)
	}
}

func TestResolveEmptyGroupsYieldsEmptyNonNilSet(t *testing.T) {
	tx := newFakeTx() // 没有任何组成员关系

	filter, err := New(nil).Resolve(context.Background(), tx, viewer())
	if err != nil {
		t.Fatalf("Resolve() error = %v, want nil", err)
	}

	if filter.GroupIDs == nil {
		t.Fatal("GroupIDs = nil, want an empty non-nil slice (stable JSON/SQL rendering)")
	}
	if len(filter.GroupIDs) != 0 {
		t.Errorf("GroupIDs = %v, want empty", filter.GroupIDs)
	}
	for _, allowed := range [][]string{{}, {groupA}} {
		if filter.CanReadTag(toGroupIDs(allowed)) {
			t.Errorf("CanReadTag(%v) = true for a group-less principal, want false", allowed)
		}
	}
}

func TestResolvePropagatesRepoErrors(t *testing.T) {
	tx := newFakeTx()
	tx.identities.err = errors.New("db down")

	if _, err := New(nil).Resolve(context.Background(), tx, viewer()); err == nil {
		t.Fatal("Resolve() error = nil, want the repository error")
	}
}

func TestResolveWithPoliciesReturnsSnapshotOfBoth(t *testing.T) {
	tx := newFakeTx()
	tx.identities.setGroups("u-viewer", groupA)
	tx.policies.set(tagAdult, groupB)

	filter, policies, err := New(nil).ResolveWithPolicies(context.Background(), tx, viewer(groupA))
	if err != nil {
		t.Fatalf("ResolveWithPolicies() error = %v, want nil", err)
	}
	if len(filter.GroupIDs) != 1 || filter.GroupIDs[0] != groupA {
		t.Errorf("filter.GroupIDs = %v, want [%s]", filter.GroupIDs, groupA)
	}
	if len(policies) != 1 || policies[0].TagID != tagAdult {
		t.Fatalf("policies = %+v, want the single tag_policies row for %s", policies, tagAdult)
	}
	if len(policies[0].GroupIDs) != 1 || policies[0].GroupIDs[0] != groupB {
		t.Errorf("policies[0].GroupIDs = %v, want [%s]", policies[0].GroupIDs, groupB)
	}
}

// ---- Check: 基本放行 ------------------------------------------------------

func TestCheckAllowsPublishedModelWithUnrestrictedTags(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA) // 有策略但模型没打这个标签
	model := publishedModel(tx, "s-1")

	d := New(nil).Check(context.Background(), tx, viewer(), model,
		[]domain.Tag{tag(tagPlain)}, nil)

	if !d.Allowed {
		t.Fatalf("Check() = %+v, want allowed (unrestricted tag, active source, published)", d)
	}
	if d.Reason != ReasonAllowed {
		t.Errorf("Reason = %q, want %q", d.Reason, ReasonAllowed)
	}
}

func TestCheckAllowsWhenRestrictedTagGroupSatisfied(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	model := publishedModel(tx, "s-1")

	d := New(nil).Check(context.Background(), tx, viewer(groupA), model,
		[]domain.Tag{tag(tagPlain), tag(tagAdult)}, nil)

	if !d.Allowed {
		t.Fatalf("Check() = %+v, want allowed (viewer is in the allowed group)", d)
	}
}

// ---- Check: 拒绝分支 ------------------------------------------------------

func TestCheckDeniesEmptyAllowedGroupsForEveryone(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult) // 空允许集 = 任何人都不可读
	model := publishedModel(tx, "s-1")

	// 无论角色、无论组（包括恰好同名组的成员与管理员）都不可读。
	for name, p := range map[string]domain.Principal{
		"no-groups":       viewer(),
		"group-a":         viewer(groupA),
		"groups-a-and-b":  viewer(groupA, groupB),
		"admin-no-groups": admin(),
		"admin-group-a":   admin(groupA),
	} {
		t.Run(name, func(t *testing.T) {
			d := New(nil).Check(context.Background(), tx, p, model,
				[]domain.Tag{tag(tagAdult)}, nil)
			if d.Allowed {
				t.Fatalf("Check() = %+v, want denied: empty allowed group set is unreadable for all", d)
			}
			if d.Reason != ReasonTagGroupUnmet {
				t.Errorf("Reason = %q, want %q", d.Reason, ReasonTagGroupUnmet)
			}
		})
	}
}

func TestCheckDeniesPartialGroupMembership(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	model := publishedModel(tx, "s-1")

	d := New(nil).Check(context.Background(), tx, viewer(groupB), model,
		[]domain.Tag{tag(tagAdult)}, nil)

	if d.Allowed || d.Reason != ReasonTagGroupUnmet {
		t.Fatalf("Check() = %+v, want denied with %s (group B is not allowed)", d, ReasonTagGroupUnmet)
	}
}

// 两个受限标签各自授权不同组：必须同时满足，缺一不可。
func TestCheckRequiresAllRestrictedTags(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	tx.policies.set(tagGore, groupB)
	model := publishedModel(tx, "s-1")
	tags := []domain.Tag{tag(tagPlain), tag(tagAdult), tag(tagGore)}

	cases := []struct {
		name   string
		p      domain.Principal
		allow  bool
		reason string
	}{
		{"no-groups", viewer(), false, ReasonTagGroupUnmet},
		{"only-a", viewer(groupA), false, ReasonTagGroupUnmet},
		{"only-b", viewer(groupB), false, ReasonTagGroupUnmet},
		{"a-and-b", viewer(groupA, groupB), true, ReasonAllowed},
		{"admin-only-a", admin(groupA), false, ReasonTagGroupUnmet},
		{"admin-a-and-b", admin(groupA, groupB), true, ReasonAllowed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := New(nil).Check(context.Background(), tx, tc.p, model, tags, nil)
			if d.Allowed != tc.allow {
				t.Fatalf("Check().Allowed = %v, want %v (reason %q)", d.Allowed, tc.allow, d.Reason)
			}
			if d.Reason != tc.reason {
				t.Errorf("Reason = %q, want %q", d.Reason, tc.reason)
			}
		})
	}
}

func TestCheckDoesNotGrantRestrictedReadToAdmin(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	model := publishedModel(tx, "s-1")

	d := New(nil).Check(context.Background(), tx, admin(), model,
		[]domain.Tag{tag(tagAdult)}, nil)

	if d.Allowed {
		t.Fatal("Check() allowed an admin without the required group; 管理权不带来受限资产读取权")
	}
}

func TestCheckDeniesNotPublished(t *testing.T) {
	for _, state := range []domain.ModelState{
		domain.ModelPendingReview,
		domain.ModelRejected,
		domain.ModelUnavailable,
	} {
		t.Run(string(state), func(t *testing.T) {
			tx := newFakeTx()
			model := publishedModel(tx, "s-1")
			model.State = state

			d := New(nil).Check(context.Background(), tx, viewer(), model,
				[]domain.Tag{tag(tagPlain)}, nil)

			if d.Allowed || d.Reason != ReasonNotPublished {
				t.Fatalf("Check() = %+v, want denied with %s", d, ReasonNotPublished)
			}
		})
	}
}

func TestCheckDeniesSourceNotActive(t *testing.T) {
	for name, status := range map[string]domain.SourceStatus{
		"missing":        domain.SourceMissing,
		"pending":        domain.SourcePending,
		"status-unknown": domain.SourceStatus("something-else"),
	} {
		t.Run(name, func(t *testing.T) {
			tx := newFakeTx()
			tx.sources.set("s-1", status)
			model := &domain.Model{ID: "m-1", SourceID: "s-1", State: domain.ModelPublished}

			d := New(nil).Check(context.Background(), tx, viewer(), model,
				[]domain.Tag{tag(tagPlain)}, nil)

			if d.Allowed || d.Reason != ReasonSourceMissing {
				t.Fatalf("Check() = %+v, want denied with %s", d, ReasonSourceMissing)
			}
		})
	}
}

func TestCheckDeniesWhenSourceRowIsGone(t *testing.T) {
	tx := newFakeTx()
	model := &domain.Model{ID: "m-1", SourceID: "s-gone", State: domain.ModelPublished}

	d := New(nil).Check(context.Background(), tx, viewer(), model, nil, nil)
	if d.Allowed || d.Reason != ReasonSourceMissing {
		t.Fatalf("Check() = %+v, want denied with %s", d, ReasonSourceMissing)
	}
}

func TestCheckDeniesInactiveOrAnonymousPrincipal(t *testing.T) {
	tx := newFakeTx()
	model := publishedModel(tx, "s-1")

	anonymous := viewer()
	anonymous.UserID = ""

	inactive := viewer()
	inactive.Active = false

	cases := map[string]struct {
		p      domain.Principal
		reason string
	}{
		"anonymous": {anonymous, ReasonNotAuthenticated},
		"inactive":  {inactive, ReasonAccountInactive},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := New(nil).Check(context.Background(), tx, tc.p, model, nil, nil)
			if d.Allowed || d.Reason != tc.reason {
				t.Fatalf("Check() = %+v, want denied with %q", d, tc.reason)
			}
		})
	}
}

func TestCheckFailsClosedOnLookupError(t *testing.T) {
	tx := newFakeTx()
	model := publishedModel(tx, "s-1")
	tx.policies.err = errors.New("db down")

	d := New(nil).Check(context.Background(), tx, viewer(groupA), model,
		[]domain.Tag{tag(tagAdult)}, nil)

	if d.Allowed || d.Reason != ReasonLookupFailed {
		t.Fatalf("Check() = %+v, want fail-closed with %s", d, ReasonLookupFailed)
	}
}

// policies 为 nil 时 Check 必须在调用方事务内自行读取策略，避免跨事务判定。
func TestCheckLoadsPoliciesFromTxWhenNotProvided(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	model := publishedModel(tx, "s-1")

	denied := New(nil).Check(context.Background(), tx, viewer(groupB), model, []domain.Tag{tag(tagAdult)}, nil)
	if denied.Allowed {
		t.Fatalf("Check() = %+v, want denied when policies are loaded from tx", denied)
	}
	if tx.policies.allQueries() != 1 {
		t.Errorf("Policies().All() calls = %d, want 1", tx.policies.allQueries())
	}

	allowed := New(nil).Check(context.Background(), tx, viewer(groupA), model, []domain.Tag{tag(tagAdult)}, nil)
	if !allowed.Allowed {
		t.Fatalf("Check() = %+v, want allowed for the allowed group", allowed)
	}
}

func TestCheckWithExplicitPoliciesDoesNotQueryRepo(t *testing.T) {
	tx := newFakeTx()
	model := publishedModel(tx, "s-1")

	d := New(nil).Check(context.Background(), tx, viewer(), model,
		[]domain.Tag{tag(tagAdult)},
		[]domain.TagPolicy{{TagID: tagAdult, GroupIDs: []domain.GroupID{groupA}}})

	if d.Allowed {
		t.Fatalf("Check() = %+v, want denied (explicit policy allows only group A)", d)
	}
	if n := tx.policies.allQueries(); n != 0 {
		t.Errorf("Policies().All() calls = %d, want 0 when policies are provided", n)
	}
}

// ---- CheckTagEditable -----------------------------------------------------

func TestCheckTagEditableRejectsRestrictedTagsForOrdinaryEditing(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)

	// 受限标签只能经审核用例修改：普通编辑路径对 editor/admin 都拒绝。
	for name, p := range map[string]domain.Principal{
		"editor": editor(groupA),
		"admin":  admin(groupA),
	} {
		t.Run(name, func(t *testing.T) {
			d := New(nil).CheckTagEditable(context.Background(), tx, p, tagAdult)
			if d.Allowed || d.Reason != ReasonTagRestricted {
				t.Fatalf("CheckTagEditable(restricted) = %+v, want denied with %s", d, ReasonTagRestricted)
			}
		})
	}

	// viewer 连普通标签都不能编辑，拒因取更根本的角色不足。
	t.Run("viewer", func(t *testing.T) {
		d := New(nil).CheckTagEditable(context.Background(), tx, viewer(groupA), tagAdult)
		if d.Allowed || d.Reason != ReasonRoleInsufficient {
			t.Fatalf("CheckTagEditable(restricted, viewer) = %+v, want denied with %s", d, ReasonRoleInsufficient)
		}
	})
}

func TestCheckTagEditableAllowsEditorsOnUnrestrictedTags(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA) // 只限制 adult

	d := New(nil).CheckTagEditable(context.Background(), tx, editor(), tagPlain)
	if !d.Allowed || d.Reason != ReasonAllowed {
		t.Fatalf("CheckTagEditable(unrestricted) = %+v, want allowed", d)
	}
}

func TestCheckTagEditableRejectsViewers(t *testing.T) {
	tx := newFakeTx()

	d := New(nil).CheckTagEditable(context.Background(), tx, viewer(), tagPlain)
	if d.Allowed || d.Reason != ReasonRoleInsufficient {
		t.Fatalf("CheckTagEditable(viewer) = %+v, want denied with %s", d, ReasonRoleInsufficient)
	}
}

func TestCheckTagEditableRejectsInactiveOrAnonymous(t *testing.T) {
	tx := newFakeTx()

	anonymous := editor()
	anonymous.UserID = ""
	inactive := editor()
	inactive.Active = false

	if d := New(nil).CheckTagEditable(context.Background(), tx, anonymous, tagPlain); d.Allowed || d.Reason != ReasonNotAuthenticated {
		t.Fatalf("anonymous = %+v, want %s", d, ReasonNotAuthenticated)
	}
	if d := New(nil).CheckTagEditable(context.Background(), tx, inactive, tagPlain); d.Allowed || d.Reason != ReasonAccountInactive {
		t.Fatalf("inactive = %+v, want %s", d, ReasonAccountInactive)
	}
}

func TestCheckTagEditableRejectsEmptyTagID(t *testing.T) {
	tx := newFakeTx()

	d := New(nil).CheckTagEditable(context.Background(), tx, editor(), "")
	if d.Allowed || d.Reason != ReasonTagUnknown {
		t.Fatalf("CheckTagEditable(empty id) = %+v, want denied with %s", d, ReasonTagUnknown)
	}
}

func TestCheckTagsEditableRejectsBatchIfAnyTagIsRestricted(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagGore)

	d := New(nil).CheckTagsEditable(context.Background(), tx, editor(), []domain.TagID{tagPlain, tagGore})
	if d.Allowed || d.Reason != ReasonTagRestricted {
		t.Fatalf("CheckTagsEditable() = %+v, want denied with %s", d, ReasonTagRestricted)
	}

	ok := New(nil).CheckTagsEditable(context.Background(), tx, editor(), []domain.TagID{tagPlain})
	if !ok.Allowed {
		t.Fatalf("CheckTagsEditable(unrestricted) = %+v, want allowed", ok)
	}

	empty := New(nil).CheckTagsEditable(context.Background(), tx, editor(), nil)
	if !empty.Allowed {
		t.Fatalf("CheckTagsEditable(no tags) = %+v, want allowed (no-op batch)", empty)
	}
}

// 判定必须可重入且无状态：并发调用不应互相影响（-race 也会验证这一点）。
func TestEvaluatorIsSafeForConcurrentUse(t *testing.T) {
	tx := newFakeTx()
	tx.policies.set(tagAdult, groupA)
	model := publishedModel(tx, "s-1")
	eval := New(nil)

	done := make(chan domain.Decision, 8)
	for i := 0; i < 8; i++ {
		go func(inGroup bool) {
			p := viewer()
			if inGroup {
				p = viewer(groupA)
			}
			done <- eval.Check(context.Background(), tx, p, model, []domain.Tag{tag(tagAdult)}, nil)
		}(i%2 == 0)
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// 时钟仅用于策略变更写入；New(nil) 必须可用（测试与只读路径）。
func TestNewAcceptsNilClock(t *testing.T) {
	eval := New(nil)
	if eval == nil {
		t.Fatal("New(nil) = nil")
	}
	_ = eval.Clock()
}

func toGroupIDs(groups []string) []domain.GroupID {
	out := make([]domain.GroupID, len(groups))
	for i, g := range groups {
		out[i] = domain.GroupID(g)
	}
	return out
}
