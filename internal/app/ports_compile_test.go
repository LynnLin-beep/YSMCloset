package app_test

// 本文件没有 Test 函数：它用编译期断言锁住版本管理的端口签名与领域字段。
//
// 为什么用编译期断言而不是运行期测试：这些断言的价值在于「签名一改就编译失败」，
// 让 Task 3/4（适配器）与 Task 6/7（用例/HTTP）在契约漂移时立刻红掉，而不是
// 在运行期用错参数顺序才发现。断言体永远不会被执行。
//
// 关键写法（M5 评审后的硬要求）：实参一律用**显式声明类型的具名变量**，返回值一律
// 赋给同样显式声明类型的变量。若图省事写成 `f(ctx, "m", "k", ..., 1_000_000, now)`
// 这种未类型化常量，`int64 → int` 之类的漂移会被常量隐式转换悄悄吃掉，断言形同虚设。
// 自检方式：把 ports.go 里 `versionSort int64` 改成 `int`，本文件必须编译失败
// （报告 §F9 记录了实测输出）。
//
// 同名同类型的相邻实参（AssignGroup 的 groupKey/title/versionLabel、Ensure 的
// groupKey/title）各自用**语义对应的具名变量**传入（assertGroupKey/assertTitle/
// assertVersionLabel）：编译期仍然只能钉住类型，但参数被重排、删除或换序时，
// 断言处会立刻显出"名字与位置对不上"，评审也不必靠数逗号确认哪个是标题。

import (
	"context"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 断言用的具名变量：类型即契约。包级变量允许声明后未读，故无需逐个使用。
//
// 三个 string 各自独立命名（而不是共用一个 assertString）：AssignGroup/Ensure 里它们
// 相邻且同类型，共用变量就退化成"三个一样的占位符"，失去了表达参数角色的作用。
var (
	assertCtx          context.Context
	assertNow          time.Time
	assertID           domain.ModelID
	assertGroup        domain.ModelGroupID
	assertVis          domain.VisibilityFilter
	assertGroupKey     string
	assertTitle        string
	assertVersionLabel string
	assertSort         int64
	assertIDs          []domain.ModelID
	assertLocked       bool

	assertErr       error
	assertGroupRef  *domain.ModelGroup
	assertGroups    []domain.ModelGroup
	assertSummaries []domain.ModelSummary
	assertVersions  []domain.ModelVersion
)

// ModelRepo 的版本组方法签名（Task 5/6 调用）。
//
// 参数：modelID=domain.ModelID，groupKey/title/versionLabel=string，versionSort=int64，
// now=time.Time；AssignGroup 返回 error（不是 bool），Versions 返回
// ([]domain.ModelVersion, error)。
var _ = func(r app.ModelRepo) {
	assertErr = r.AssignGroup(assertCtx, assertID, assertGroupKey, assertTitle, assertVersionLabel, assertSort, assertNow)
	assertVersions, assertErr = r.Versions(assertCtx, assertVis, assertID)
}

// GroupRepo 的全部方法签名（Task 6/7 调用）。
//
// 组 ID 一律是 domain.ModelGroupID：它与 ACL 用户组的 domain.GroupID 是不同类型，
// 故意不能互换（见 ModelGroupID 的注释）。返回类型逐个钉死：
// Ensure/Get → (*domain.ModelGroup, error)、List → ([]domain.ModelGroup, error)、
// Rename/AssignMembers → error、Members → ([]domain.ModelSummary, error)。
var _ = func(g app.GroupRepo) {
	assertGroupRef, assertErr = g.Ensure(assertCtx, assertGroupKey, assertTitle, assertNow)
	assertGroupRef, assertErr = g.Get(assertCtx, assertGroup)
	assertGroups, assertErr = g.List(assertCtx)
	assertErr = g.Rename(assertCtx, assertGroup, assertTitle, assertNow)
	assertErr = g.AssignMembers(assertCtx, assertGroup, assertIDs, assertLocked, assertNow)
	assertSummaries, assertErr = g.Members(assertCtx, assertGroup)
}

// ModelSummary 的 6 个新字段：名字和类型都钉死（lowerCamel 的 JSON tag 无法在编译期断言，
// 由 Task 7 的 OpenAPI + 路由测试覆盖）。
var _ = func(m domain.ModelSummary) {
	assertGroupKey = m.GroupKey
	assertTitle = m.GroupTitle
	assertVersionLabel = m.VersionLabel
	assertSort = m.VersionSort // 改成 int 会编译失败：int 不能赋给 int64
	var count int = m.VersionCount
	_ = count
	var notes string = m.Notes
	_ = notes
}

// ModelVersion：每个字段的类型即契约（VersionSort 必须是 int64，而非 int）。
var _ = func(v domain.ModelVersion) {
	assertID = v.ModelID
	assertVersionLabel = v.VersionLabel
	assertSort = v.VersionSort
	var state domain.ModelState = v.State
	_ = state
	var caps domain.CapabilitySet = v.Capability // 必须是 CapabilitySet，不是单个状态
	_ = caps
	_ = v.PreviewUnavailableReason // string
	_ = v.Notes                    // string
	var isCurrent bool = v.IsCurrent
	_ = isCurrent
}

// ModelGroup：ID 是 ModelGroupID（不是 ACL 的 GroupID），CreatedAt 是 time.Time。
var _ = func(g domain.ModelGroup) {
	assertGroup = g.ID
	assertGroupKey = g.GroupKey
	assertTitle = g.Title
	var manual bool = g.Manual
	_ = manual
	var memberCount int = g.MemberCount
	_ = memberCount
	var created time.Time = g.CreatedAt
	_ = created
}

// ModelDetail 的同步字段：Group 是指针，Versions 是值切片。
var _ = func(d domain.ModelDetail) {
	assertGroupRef = d.Group
	assertVersions = d.Versions
}

// MetadataPatch.Notes 是三态指针：nil（不改）/ 空串（清空）/ 有值（覆盖）。
var _ = func(p domain.MetadataPatch) {
	var notes *string = p.Notes
	_ = notes
	// 反方向断言：字段必须接受 *string（改成 string 就编译失败）。
	_ = domain.MetadataPatch{Notes: &assertGroupKey}
}

// SearchSpec.Ungrouped 是反向布尔：零值 = 按组收敛（默认行为）。
var _ = func(s domain.SearchSpec) {
	var ungrouped bool = s.Ungrouped
	_ = ungrouped
	_ = domain.SearchSpec{Ungrouped: assertLocked}
}

// 组合根新增的依赖与开关字段。
var _ = func(deps app.Deps, cfg app.Config) {
	var groups app.GroupRepo = deps.Groups
	_ = groups
	var allow bool = cfg.AllowPackageDownload
	_ = allow
	var limit int64 = cfg.PackageMaxBytes
	_ = limit
}

// 新增的两个哨兵：用例层返回，httpapi 只据其映射 409/413。
var _ = []error{domain.ErrConflict, domain.ErrPayloadTooLarge}
