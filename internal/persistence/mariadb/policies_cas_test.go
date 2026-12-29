package mariadb

import (
	"context"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件钉住 PolicyRepo.SetIfMatch 的 CAS 语义（If-Match 的落点，ADR 0010）。
//
// 为什么必须有仓储级用例：授权写路径的丢失更新挡不住靠"用例层先读后写"——
// REPEATABLE READ 下两个事务读到同一个版本都能写成功。条件写必须发生在 SQL 里，
// 而这条语义（比较哪个值、成功后版本必须变、不成立时一行都不能写）只有直接打仓储才看得清。
//
// 两条容易退化的边界各有用例：
//   - expected 指向 0 表示"我认为策略还不存在"，与 nil（没带 If-Match）不是一回事；
//   - 成功的写入必须**换**版本号，否则同一微秒内的第二次写会让 CAS 永远通过。

func seedPolicyTag(t *testing.T, db *DB, tagID domain.TagID, groups ...domain.GroupID) {
	t.Helper()
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{ID: tagID, Type: domain.TagRating, Name: string(tagID), Canonical: string(tagID)}); err != nil {
			return err
		}
		for _, g := range groups {
			if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: g, Name: string(g), CreatedAt: testNow}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed tag/groups: %v", err)
	}
}

func policyVersion(t *testing.T, db *DB, tagID domain.TagID) (int64, []domain.GroupID) {
	t.Helper()
	var (
		p   *domain.TagPolicy
		err error
	)
	if err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		p, err = tx.Policies().ForTag(ctx, tagID)
		return err
	}); err != nil {
		t.Fatalf("ForTag: %v", err)
	}
	return p.UpdatedAt.UnixMicro(), p.GroupIDs
}

func setIfMatch(t *testing.T, db *DB, tagID domain.TagID, groups []domain.GroupID,
	expected *int64, at time.Time) bool {
	t.Helper()
	var applied bool
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		applied, err = tx.Policies().SetIfMatch(ctx, tagID, groups, expected, at)
		return err
	}); err != nil {
		t.Fatalf("SetIfMatch: %v", err)
	}
	return applied
}

func TestPolicySetIfMatchCAS(t *testing.T) {
	db := openTestDB(t)
	seedPolicyTag(t, db, "tag-r18", "group-a", "group-b")

	// 首次写入（无 If-Match 语义）：建行并拿到 v1。
	if !setIfMatch(t, db, "tag-r18", []domain.GroupID{"group-a"}, nil, testNow) {
		t.Fatal("nil expected 应当无条件写入")
	}
	v1, groups1 := policyVersion(t, db, "tag-r18")
	if v1 == 0 || len(groups1) != 1 || groups1[0] != "group-a" {
		t.Fatalf("首次写入后 version=%d groups=%v", v1, groups1)
	}

	// 带正确版本：写入成功，且版本必须推进。
	if !setIfMatch(t, db, "tag-r18", []domain.GroupID{"group-b"}, &v1, testNow.Add(time.Microsecond)) {
		t.Fatal("带正确版本的写入应当成功")
	}
	v2, groups2 := policyVersion(t, db, "tag-r18")
	if v2 == v1 {
		t.Fatalf("写入后版本没变（%d）：同一微秒内的第二次写会让 CAS 永远通过", v1)
	}
	if len(groups2) != 1 || groups2[0] != "group-b" {
		t.Fatalf("写入后 groups=%v want [group-b]", groups2)
	}

	// 带陈旧版本：必须拒绝，且一行都不许改。
	if setIfMatch(t, db, "tag-r18", []domain.GroupID{"group-a"}, &v1, testNow.Add(2*time.Microsecond)) {
		t.Fatal("陈旧版本必须被拒绝")
	}
	v3, groups3 := policyVersion(t, db, "tag-r18")
	if v3 != v2 || len(groups3) != 1 || groups3[0] != "group-b" {
		t.Fatalf("被拒的写入改动了状态：version %d→%d groups=%v", v2, v3, groups3)
	}

	// expected=0（"我认为策略还不存在"）在策略已存在时必须被拒绝。
	zero := int64(0)
	if setIfMatch(t, db, "tag-r18", []domain.GroupID{"group-a"}, &zero, testNow.Add(3*time.Microsecond)) {
		t.Fatal("策略已存在时 expected=0 必须被拒绝（否则它就成了无条件覆盖）")
	}

	// 反向：策略确实不存在时，expected=0 才是合法的"创建"。
	seedPolicyTag(t, db, "tag-new")
	zero = 0
	if !setIfMatch(t, db, "tag-new", nil, &zero, testNow) {
		t.Fatal("策略不存在时 expected=0 应当允许创建")
	}
	if setIfMatch(t, db, "tag-new", nil, &zero, testNow.Add(time.Microsecond)) {
		t.Fatal("策略已由自己创建后，再来一次 expected=0 必须被拒绝")
	}
}
