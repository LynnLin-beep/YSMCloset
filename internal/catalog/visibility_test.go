package catalog_test

import (
	"context"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/catalog"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestDefaultVisibilityMatchesFrozenSemantics 校验 DefaultVisibility 与冻结的
// domain.VisibilityFilter 语义一致，且任何「无法判定」都收敛为不可见（非 fail-open）。
func TestDefaultVisibilityMatchesFrozenSemantics(t *testing.T) {
	vis := catalog.DefaultVisibility{}
	ctx := context.Background()

	cases := []struct {
		name   string
		mutate func(f *fixture)
		prin   func(f *fixture) domain.Principal
		want   bool
	}{
		{
			name: "published_active_no_restricted",
			want: true,
		},
		{
			name: "inactive_principal",
			prin: func(f *fixture) domain.Principal {
				p := f.editor
				p.Active = false
				return p
			},
			want: false,
		},
		{
			name: "pending_review",
			mutate: func(f *fixture) {
				f.tx.models.models[modelID].State = domain.ModelPendingReview
			},
			want: false,
		},
		{
			name: "source_missing",
			mutate: func(f *fixture) {
				f.tx.sources.sources[sourceID] = domain.Source{ID: sourceID, Status: domain.SourceMissing}
			},
			want: false,
		},
		{
			name: "source_record_absent",
			mutate: func(f *fixture) {
				delete(f.tx.sources.sources, sourceID)
			},
			want: false,
		},
		{
			name: "restricted_group_satisfied",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{{ID: tagSecret, Type: domain.TagCustom}}
			},
			want: true,
		},
		{
			name: "restricted_group_unmet",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{{ID: tagSecret, Type: domain.TagCustom}}
			},
			prin: func(f *fixture) domain.Principal {
				return f.admin // 管理员角色不带来受限资产读取权
			},
			want: false,
		},
		{
			name: "restricted_empty_allow_set",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{{ID: tagSecret, Type: domain.TagCustom}}
				f.tx.policies.policies[tagSecret] = domain.TagPolicy{TagID: tagSecret, GroupIDs: nil}
			},
			want: false,
		},
		{
			name: "two_restricted_tags_both_met",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{
					{ID: tagSecret, Type: domain.TagCustom},
					{ID: tagOtherRestricted, Type: domain.TagCustom},
				}
				f.tx.policies.policies[tagOtherRestricted] = domain.TagPolicy{TagID: tagOtherRestricted, GroupIDs: []domain.GroupID{groupSecret}}
			},
			want: true,
		},
		{
			name: "two_restricted_tags_one_met",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{
					{ID: tagSecret, Type: domain.TagCustom},
					{ID: tagOtherRestricted, Type: domain.TagCustom},
				}
				f.tx.policies.policies[tagOtherRestricted] = domain.TagPolicy{TagID: tagOtherRestricted, GroupIDs: []domain.GroupID{otherGroup}}
				f.tx.tags.tags[tagOtherRestricted] = domain.Tag{ID: tagOtherRestricted, Type: domain.TagCustom}
			},
			want: false,
		},
		{
			name: "no_tags_at_all",
			mutate: func(f *fixture) {
				delete(f.tx.models.tags, modelID)
			},
			want: true,
		},
		{
			name: "tags_repo_reports_missing",
			mutate: func(f *fixture) {
				f.tx.models.tagsErr = domain.ErrNotFound
			},
			want: false,
		},
		{
			name: "unrestricted_tag_no_policy",
			mutate: func(f *fixture) {
				f.tx.models.tags[modelID] = []domain.Tag{{ID: tagAuthor, Type: domain.TagAuthor}}
			},
			prin: func(f *fixture) domain.Principal {
				p := f.viewer
				return p
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			p := f.editor
			if tc.prin != nil {
				p = tc.prin(f)
			}
			m, err := f.tx.models.Get(ctx, modelID)
			if err != nil {
				t.Fatalf("取模型失败: %v", err)
			}
			got, err := vis.Visible(ctx, f.tx, p, m)
			if err != nil {
				t.Fatalf("Visible 返回错误: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Visible = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestNewFallsBackToDefaultVisibility 未注入端口时必须使用非 fail-open 的默认判定。
func TestNewFallsBackToDefaultVisibility(t *testing.T) {
	f := newFixture(t, true)
	svc := catalog.New(catalog.Deps{Clock: fakeClock{now: testNow}})
	f.tx.models.models[modelID].State = domain.ModelPendingReview
	if _, err := svc.Patch(context.Background(), f.tx, f.editor, modelID, 3, domain.MetadataPatch{DisplayName: strPtr("x")}); err == nil {
		t.Fatal("默认可见性判定下未发布模型不应可编辑")
	}
}
