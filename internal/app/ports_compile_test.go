package app_test

// 本文件没有 Test 函数：它用编译期断言锁住版本管理的端口签名与领域字段。
//
// 为什么用编译期断言而不是运行期测试：这些断言的价值在于「签名一改就编译失败」，
// 让 Task 3/4（适配器）与 Task 6/7（用例/HTTP）在契约漂移时立刻红掉，而不是
// 在运行期用错参数顺序才发现。断言体永远不会被执行。

import (
	"context"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// ModelRepo 的版本组方法签名（Task 5/6 调用）。
var _ = func(ctx context.Context, r app.ModelRepo, vis domain.VisibilityFilter) {
	_ = r.AssignGroup(ctx, "m", "k", "t", "1.0", 1_000_000, time.Now())
	_, _ = r.Versions(ctx, vis, "m")
}

// GroupRepo 的全部方法签名（Task 6/7 调用）。
//
// 组 ID 一律是 domain.ModelGroupID：它与 ACL 用户组的 domain.GroupID 是不同类型，
// 故意不能互换（见 ModelGroupID 的注释）。
var _ = func(ctx context.Context, g app.GroupRepo) {
	_, _ = g.Ensure(ctx, "k", "title", time.Now())
	_, _ = g.Get(ctx, domain.ModelGroupID("g"))
	_, _ = g.List(ctx)
	_ = g.Rename(ctx, domain.ModelGroupID("g"), "new", time.Now())
	_ = g.AssignMembers(ctx, domain.ModelGroupID("g"), []domain.ModelID{"m"}, true, time.Now())
	_, _ = g.Members(ctx, domain.ModelGroupID("g"))
}

// 领域类型字段可读可写，且 JSON 视图与 OpenAPI 的 lowerCamel 约定一致。
var _ = func() {
	summary := domain.ModelSummary{
		GroupKey:     "k",
		GroupTitle:   "t",
		VersionLabel: "1.0",
		VersionSort:  1_000_000,
		VersionCount: 2,
		Notes:        "引擎要求：≥ 2.4",
	}
	version := domain.ModelVersion{
		ModelID:                  "m",
		VersionLabel:             summary.VersionLabel,
		VersionSort:              summary.VersionSort,
		State:                    domain.ModelPublished,
		Capability:               domain.CapabilitySet{Indexed: domain.CapabilityOK},
		PreviewUnavailableReason: "",
		Notes:                    summary.Notes,
		IsCurrent:                true,
	}
	group := domain.ModelGroup{
		ID:          domain.ModelGroupID("g"),
		GroupKey:    summary.GroupKey,
		Title:       summary.GroupTitle,
		Manual:      false,
		MemberCount: summary.VersionCount,
		CreatedAt:   time.Now(),
	}
	_ = domain.ModelDetail{Group: &group, Versions: []domain.ModelVersion{version}}
}

// SearchSpec.Ungrouped 是反向布尔：零值 = 按组收敛（默认行为）。
var _ = func(spec domain.SearchSpec) {
	_ = spec.Ungrouped
	_ = domain.SearchSpec{Ungrouped: true}
}

// MetadataPatch.Notes 是三态指针：nil（不改）/ 空串（清空）/ 有值（覆盖）。
var _ = func(p *string) {
	_ = domain.MetadataPatch{Notes: p}
}

// 组合根新增的依赖与开关字段。
var _ = func(g app.GroupRepo, cfg app.Config) {
	_ = app.Deps{Groups: g}
	_ = cfg.AllowPackageDownload
	_ = cfg.PackageMaxBytes
}

// 新增的两个哨兵：用例层返回，httpapi 只据其映射 409/413。
var _ = []error{domain.ErrConflict, domain.ErrPayloadTooLarge}
