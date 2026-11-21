package app

// 本文件测版本列表用例（Task 6，设计稿 §5.1、§7）。
//
// 断言重点是与 brief 对齐的三条口径：
//   - 不可见版本不出现（与详情一致：不可见 = 不存在）；
//   - 目标版本不可见 → domain.ErrNotFound（不泄露存在性）；
//   - 顺序 version_sort DESC / updated_at DESC / id ASC，IsCurrent 只对传入 modelID 为 true。

import (
	"errors"
	"testing"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// seedVersionGroup 造一个组：三个版本 1.0 / 1.9 / 1.10，其中 1.0 挂"只允许另一组"的受限标签。
//
// 返回组内三条版本的模型 ID，方便测试按需引用。
func seedVersionGroup(t *testing.T) (ta *testApp, groupID domain.ModelGroupID, v10, v19, v110 domain.ModelID) {
	t.Helper()
	ta = newTestApp(t)
	group, err := ta.groups.Ensure(t.Context(), "miku", "Miku", fixedNow)
	if err != nil {
		t.Fatalf("ensure group: %v", err)
	}
	groupID = group.ID

	other := domain.GroupID("grp-other")
	ta.models.add(&fakeModel{
		id: "mdl-v10", displayName: "Miku 1.0", state: domain.ModelPublished,
		versionLabel: "1.0", versionSort: versionSort(1, 0, 0),
		updatedAt: fixedNow, rowVersion: 1, groupID: groupID,
		// 受限：只授权给"另一组"，当前主体不在其中 → 该版本不可见。
		restricted: true, allowedGroups: []domain.GroupID{other},
	})
	ta.models.add(&fakeModel{
		id: "mdl-v19", displayName: "Miku 1.9", state: domain.ModelPublished,
		versionLabel: "1.9", versionSort: versionSort(1, 9, 0),
		updatedAt: fixedNow.Add(-1), rowVersion: 1, groupID: groupID,
	})
	ta.models.add(&fakeModel{
		id: "mdl-v110", displayName: "Miku 1.10", state: domain.ModelPublished,
		versionLabel: "1.10", versionSort: versionSort(1, 10, 0),
		updatedAt: fixedNow.Add(-2), rowVersion: 1, groupID: groupID,
	})
	return ta, groupID, "mdl-v10", "mdl-v19", "mdl-v110"
}

func TestVersionsHidesInvisibleVersions(t *testing.T) {
	ta, _, _, v19, v110 := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	versions, err := ta.Versions(t.Context(), p, v19)
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("len(versions) = %d, want 2（1.0 不可见，不得出现）", len(versions))
	}
	for _, v := range versions {
		if v.VersionLabel == "1.0" {
			t.Fatalf("不可见版本 1.0 出现在结果里: %+v", versions)
		}
	}
	// 1.10 必须排在 1.9 之前：数值键降序，字符串比较会把 1.10 排后。
	if versions[0].VersionLabel != "1.10" || versions[1].VersionLabel != "1.9" {
		t.Fatalf("顺序 = %q, %q；want 1.10, 1.9", versions[0].VersionLabel, versions[1].VersionLabel)
	}
	// IsCurrent 只对传入的 modelID 为 true（不是"最新版本"）。
	for _, v := range versions {
		want := v.ModelID == v19
		if v.IsCurrent != want {
			t.Fatalf("版本 %s IsCurrent = %v, want %v", v.VersionLabel, v.IsCurrent, want)
		}
	}
	if versions[0].ModelID != v110 {
		t.Fatalf("versions[0].ModelID = %q, want %q", versions[0].ModelID, v110)
	}
}

func TestVersionsNotFoundForInvisibleTarget(t *testing.T) {
	ta, _, v10, _, _ := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	versions, err := ta.Versions(t.Context(), p, v10)
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
	// 不泄露：既不能报"这个 ID 存在但你看不到"，也不能顺手返回同组其它版本。
	if len(versions) != 0 {
		t.Fatalf("不可见目标返回了 %d 条版本，want 0", len(versions))
	}
}

func TestVersionsUnknownModelNotFound(t *testing.T) {
	ta := newTestApp(t)
	if _, err := ta.Versions(t.Context(), userAdmin, "mdl-missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want domain.ErrNotFound", err)
	}
}

func TestModelDetailFillsVersions(t *testing.T) {
	ta, groupID, _, _, v110 := seedVersionGroup(t)
	p := userRegular
	p.Groups = []domain.GroupID{"grp-a"}

	detail, err := ta.ModelDetail(t.Context(), p, v110)
	if err != nil {
		t.Fatalf("ModelDetail: %v", err)
	}
	// 详情页直接用 Versions 渲染版本下拉，不能要求第二次请求（设计稿 §5.2）。
	if len(detail.Versions) != 2 {
		t.Fatalf("detail.Versions = %d 条, want 2", len(detail.Versions))
	}
	for _, v := range detail.Versions {
		if !(v.ModelID == v110) && v.IsCurrent {
			t.Fatalf("IsCurrent 落在 %s 上，want 只在 %s", v.ModelID, v110)
		}
	}
	_ = groupID
}
