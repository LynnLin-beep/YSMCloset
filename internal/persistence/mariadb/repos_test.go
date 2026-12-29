package mariadb

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

func TestSettingsDefaults(t *testing.T) {
	db := openTestDB(t)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		policy, catalog, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		// 0001 把两个代次初始化为 1。
		if policy != 1 || catalog != 1 {
			t.Fatalf("epochs = (%d, %d), want (1, 1)", policy, catalog)
		}
		return nil
	}); err != nil {
		t.Fatalf("epochs: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Settings().BumpPolicy(ctx, testNow); err != nil {
			return err
		}
		return tx.Settings().BumpCatalog(ctx, testNow)
	}); err != nil {
		t.Fatalf("bump: %v", err)
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		policy, catalog, err := tx.Settings().Epochs(ctx)
		if err != nil {
			return err
		}
		if policy != 2 || catalog != 2 {
			t.Fatalf("epochs after bump = (%d, %d), want (2, 2)", policy, catalog)
		}
		return nil
	}); err != nil {
		t.Fatalf("epochs after bump: %v", err)
	}
}

func TestUsersAndGroups(t *testing.T) {
	db := openTestDB(t)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateUser(ctx, domain.User{
			ID: "user-1", Username: "alice", PasswordHash: "$argon2id$v=19$...",
			Role: domain.RoleViewer, Active: true, CreatedAt: testNow, UpdatedAt: testNow,
		}); err != nil {
			return err
		}
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "group-a", Name: "A", CreatedAt: testNow}); err != nil {
			return err
		}
		if err := tx.Identities().AddMember(ctx, "group-a", "user-1"); err != nil {
			return err
		}
		// 幂等。
		return tx.Identities().AddMember(ctx, "group-a", "user-1")
	}); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		byID, err := tx.Identities().UserByID(ctx, "user-1")
		if err != nil {
			return err
		}
		byName, err := tx.Identities().UserByUsername(ctx, "alice")
		if err != nil {
			return err
		}
		if byID.ID != byName.ID || !byID.Active || byID.Role != domain.RoleViewer {
			t.Fatalf("users disagree: %+v vs %+v", byID, byName)
		}
		groups, err := tx.Identities().GroupsOfUser(ctx, "user-1")
		if err != nil {
			return err
		}
		if len(groups) != 1 || groups[0] != "group-a" {
			t.Fatalf("groups = %v, want [group-a]", groups)
		}
		members, err := tx.Identities().MembersOfGroup(ctx, "group-a")
		if err != nil {
			return err
		}
		if len(members) != 1 || members[0] != "user-1" {
			t.Fatalf("members = %v", members)
		}
		if _, err := tx.Identities().GroupByName(ctx, "A"); err != nil {
			return err
		}
		if _, err := tx.Identities().GroupByID(ctx, "group-a"); err != nil {
			return err
		}
		list, err := tx.Identities().ListGroups(ctx, 10)
		if err != nil {
			return err
		}
		if len(list) != 1 {
			t.Fatalf("groups = %v", list)
		}
		users, err := tx.Identities().ListUsers(ctx, "", 10)
		if err != nil {
			return err
		}
		if len(users) != 1 {
			t.Fatalf("users = %v", users)
		}
		return nil
	}); err != nil {
		t.Fatalf("read users: %v", err)
	}

	// 角色变更走 row_version CAS。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		v, err := tx.Identities().UpdateUserRole(ctx, "user-1", domain.RoleEditor, 1, testNow.Add(time.Minute))
		if err != nil {
			return err
		}
		if v != 2 {
			t.Fatalf("row_version = %d, want 2", v)
		}
		return nil
	}); err != nil {
		t.Fatalf("update role: %v", err)
	}
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Identities().UpdateUserRole(ctx, "user-1", domain.RoleAdmin, 1, testNow)
		return err
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("stale role update err = %v, want ErrPreconditionFailed", err)
	}
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Identities().UpdateUserActive(ctx, "user-missing", false, 1, testNow)
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing user err = %v, want ErrNotFound", err)
	}

	// 禁用账户 + 改密。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Identities().UpdateUserActive(ctx, "user-1", false, 2, testNow); err != nil {
			return err
		}
		return tx.Identities().UpdateUserPassword(ctx, "user-1", "$argon2id$new", testNow)
	}); err != nil {
		t.Fatalf("disable and password: %v", err)
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		u, err := tx.Identities().UserByID(ctx, "user-1")
		if err != nil {
			return err
		}
		if u.Active {
			t.Fatal("user still active")
		}
		if u.PasswordHash != "$argon2id$new" {
			t.Fatalf("password hash = %q", u.PasswordHash)
		}
		return tx.Identities().RemoveMember(ctx, "group-a", "user-1")
	}); err != nil {
		t.Fatalf("verify user: %v", err)
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		groups, err := tx.Identities().GroupsOfUser(ctx, "user-1")
		if err != nil {
			return err
		}
		if len(groups) != 0 {
			t.Fatalf("groups after removal = %v", groups)
		}
		return nil
	}); err != nil {
		t.Fatalf("groups after removal: %v", err)
	}
}

func TestSessionsLifecycle(t *testing.T) {
	db := openTestDB(t)
	hashA := []byte("hash-a")
	hashB := []byte("hash-b")

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateUser(ctx, domain.User{
			ID: "user-1", Username: "alice", PasswordHash: "x", Role: domain.RoleViewer,
			Active: true, CreatedAt: testNow, UpdatedAt: testNow,
		}); err != nil {
			return err
		}
		if err := tx.Sessions().Create(ctx, domain.Session{
			TokenHash: hashA, UserID: "user-1",
			CreatedAt: testNow, ExpiresAt: testNow.Add(time.Hour), LastSeenAt: testNow,
		}); err != nil {
			return err
		}
		return tx.Sessions().Create(ctx, domain.Session{
			TokenHash: hashB, UserID: "user-1",
			CreatedAt: testNow, ExpiresAt: testNow.Add(-time.Minute), LastSeenAt: testNow,
		})
	}); err != nil {
		t.Fatalf("create sessions: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		s, err := tx.Sessions().ByTokenHash(ctx, hashA)
		if err != nil {
			return err
		}
		if s.UserID != "user-1" || !s.ExpiresAt.Equal(testNow.Add(time.Hour)) {
			t.Fatalf("session = %+v", s)
		}
		if err := tx.Sessions().Touch(ctx, hashA, testNow.Add(time.Minute)); err != nil {
			return err
		}
		n, err := tx.Sessions().DeleteExpired(ctx, testNow)
		if err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("expired deleted = %d, want 1", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("session ops: %v", err)
	}

	// 明文令牌绝不落库：库里只有摘要，明文查不到。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Sessions().ByTokenHash(ctx, []byte("plaintext-token")); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("plaintext lookup err = %v, want ErrNotFound", err)
		}
		if _, err := tx.Sessions().ByTokenHash(ctx, hashB); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("expired session still present: %v", err)
		}
		n, err := tx.Sessions().DeleteByUser(ctx, "user-1")
		if err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("deleted by user = %d, want 1", n)
		}
		return tx.Sessions().Delete(ctx, hashA)
	}); err != nil {
		t.Fatalf("session cleanup: %v", err)
	}
}

func TestTagsAliasesMergeAndDeleteGuards(t *testing.T) {
	db := openTestDB(t)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for _, tag := range []domain.Tag{
			{ID: "tag-a", Type: domain.TagCustom, Name: "A", Canonical: "a"},
			{ID: "tag-b", Type: domain.TagCustom, Name: "B", Canonical: "b"},
			{ID: "tag-c", Type: domain.TagCustom, Name: "C", Canonical: "c"},
		} {
			if err := tx.Tags().Create(ctx, tag); err != nil {
				return err
			}
		}
		if err := tx.Identities().CreateGroup(ctx, domain.Group{ID: "group-a", Name: "a", CreatedAt: testNow}); err != nil {
			return err
		}
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		src, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src-1", RootID: "root", RelPath: "m", FileKind: domain.FileDir,
			Status: domain.SourceActive, CreatedAt: testNow, UpdatedAt: testNow,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Models().Create(ctx, domain.Model{
			ID: "model-1", SourceID: src.ID, DisplayName: "M", State: domain.ModelPublished,
			CreatedAt: testNow, UpdatedAt: testNow,
		}); err != nil {
			return err
		}
		if _, err := tx.Models().PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{AddTags: []domain.TagID{"tag-a", "tag-c"}}, testNow); err != nil {
			return err
		}
		// tag-c 受限于 group-a。
		return tx.Policies().Set(ctx, "tag-c", []domain.GroupID{"group-a"}, testNow)
	}); err != nil {
		t.Fatalf("seed tags: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Tags().ByCanonical(ctx, domain.TagCustom, "a"); err != nil {
			return err
		}
		if err := tx.Tags().Rename(ctx, "tag-b", "Bee", "bee"); err != nil {
			return err
		}
		if err := tx.Tags().AddAlias(ctx, domain.TagAlias{Alias: "alias-a", Type: domain.TagCustom, TagID: "tag-a", Canonical: "a"}); err != nil {
			return err
		}
		if _, err := tx.Tags().AliasOf(ctx, domain.TagCustom, "alias-a"); err != nil {
			return err
		}
		// 同一别名不得指向不同标签。
		err := tx.Tags().AddAlias(ctx, domain.TagAlias{Alias: "alias-a", Type: domain.TagCustom, TagID: "tag-b", Canonical: "bee"})
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("conflicting alias err = %v, want ErrValidation", err)
		}
		// 同一别名指向同一标签：只更新规范名（幂等 + 可更新）。
		if err := tx.Tags().AddAlias(ctx, domain.TagAlias{Alias: "alias-a", Type: domain.TagCustom, TagID: "tag-a", Canonical: "a2"}); err != nil {
			return err
		}
		alias, err := tx.Tags().AliasOf(ctx, domain.TagCustom, "alias-a")
		if err != nil {
			return err
		}
		if alias.Canonical != "a2" {
			t.Fatalf("alias canonical = %q, want a2", alias.Canonical)
		}
		all, err := tx.Tags().ListAll(ctx)
		if err != nil {
			return err
		}
		if len(all) != 3 {
			t.Fatalf("tags = %d, want 3", len(all))
		}
		typ := domain.TagCustom
		page, err := tx.Tags().List(ctx, &typ, "", 10)
		if err != nil {
			return err
		}
		if len(page) != 3 {
			t.Fatalf("custom tags = %d, want 3", len(page))
		}
		// tag-a 被 model-1 引用。
		n, err := tx.Tags().CountReferences(ctx, "tag-a")
		if err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("references of tag-a = %d, want 1", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("tag ops: %v", err)
	}

	// 受限标签仍被引用时禁止删除（需先改策略）。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Delete(ctx, "tag-c")
	})
	if !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("delete restricted referenced tag err = %v, want ErrPreconditionFailed", err)
	}

	// 合并：tag-a → tag-b。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Merge(ctx, "tag-a", "tag-b")
	}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if _, err := tx.Tags().Get(ctx, "tag-a"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("merged tag still exists: %v", err)
		}
		tags, err := tx.Models().TagsForModel(ctx, "model-1")
		if err != nil {
			return err
		}
		var haveB bool
		for _, tag := range tags {
			if tag.ID == "tag-b" {
				haveB = true
			}
			if tag.ID == "tag-a" {
				t.Fatal("model still references the merged tag")
			}
		}
		if !haveB {
			t.Fatalf("model tags = %+v, want tag-b", tags)
		}
		// 旧规范名保留为别名，避免旧检索条件失效。
		if _, err := tx.Tags().AliasOf(ctx, domain.TagCustom, "a"); err != nil {
			t.Fatalf("merged canonical alias missing: %v", err)
		}
		// 非受限且无人引用的标签可直接删除。
		return tx.Tags().Delete(ctx, "tag-b")
	}); err != nil {
		t.Fatalf("post-merge: %v", err)
	}

	// 自合并与跨类型合并必须被拒绝。
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Merge(ctx, "tag-c", "tag-c")
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("self merge err = %v, want ErrValidation", err)
	}
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{ID: "author-1", Type: domain.TagAuthor, Name: "A", Canonical: "a"}); err != nil {
			return err
		}
		return tx.Tags().Merge(ctx, "tag-c", "author-1")
	})
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("cross-type merge err = %v, want ErrValidation", err)
	}
}

func TestPoliciesAllAndForTag(t *testing.T) {
	db := openTestDB(t)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for _, tag := range []domain.Tag{
			{ID: "tag-a", Type: domain.TagCustom, Name: "A", Canonical: "a"},
			{ID: "tag-b", Type: domain.TagCustom, Name: "B", Canonical: "b"},
		} {
			if err := tx.Tags().Create(ctx, tag); err != nil {
				return err
			}
		}
		for _, g := range []domain.Group{{ID: "g1", Name: "g1", CreatedAt: testNow}, {ID: "g2", Name: "g2", CreatedAt: testNow}} {
			if err := tx.Identities().CreateGroup(ctx, g); err != nil {
				return err
			}
		}
		if err := tx.Policies().Set(ctx, "tag-a", []domain.GroupID{"g1", "g2"}, testNow); err != nil {
			return err
		}
		// 空允许集：任何人都不可读。
		return tx.Policies().Set(ctx, "tag-b", nil, testNow)
	}); err != nil {
		t.Fatalf("policies: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		all, err := tx.Policies().All(ctx)
		if err != nil {
			return err
		}
		if len(all) != 2 {
			t.Fatalf("policies = %+v, want 2", all)
		}
		byTag := map[domain.TagID]domain.TagPolicy{}
		for _, p := range all {
			byTag[p.TagID] = p
		}
		if len(byTag["tag-a"].GroupIDs) != 2 {
			t.Fatalf("tag-a groups = %v", byTag["tag-a"].GroupIDs)
		}
		if byTag["tag-b"].GroupIDs == nil || len(byTag["tag-b"].GroupIDs) != 0 {
			t.Fatalf("empty allow set must be an empty slice, got %#v", byTag["tag-b"].GroupIDs)
		}
		p, err := tx.Policies().ForTag(ctx, "tag-a")
		if err != nil {
			return err
		}
		if len(p.GroupIDs) != 2 {
			t.Fatalf("for tag groups = %v", p.GroupIDs)
		}
		if _, err := tx.Policies().ForTag(ctx, "tag-missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing policy err = %v, want ErrNotFound", err)
		}
		return tx.Policies().Delete(ctx, "tag-a")
	}); err != nil {
		t.Fatalf("policy ops: %v", err)
	}

	// 删除两次：第二次是 404（与 sqlite 版一致）。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Policies().Delete(ctx, "tag-a")
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("second delete err = %v, want ErrNotFound", err)
	}
}

func TestRootsAndSources(t *testing.T) {
	db := openTestDB(t)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root-1", Path: "/library", Label: "lib", Enabled: true, CreatedAt: testNow}); err != nil {
			return err
		}
		root, err := tx.Roots().Get(ctx, "root-1")
		if err != nil {
			return err
		}
		if root.Path != "/library" || !root.Enabled || root.Trusted {
			t.Fatalf("root = %+v", root)
		}
		if err := tx.Roots().SetEnabled(ctx, "root-1", false); err != nil {
			return err
		}
		if err := tx.Roots().SetTrusted(ctx, "root-1", true); err != nil {
			return err
		}
		list, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		if len(list) != 1 || list[0].Enabled || !list[0].Trusted {
			t.Fatalf("roots = %+v", list)
		}
		if err := tx.Roots().SetEnabled(ctx, "root-missing", true); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing root err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("roots: %v", err)
	}

	// 根路径唯一：由 path_hash 生成列上的唯一键保证（长文本无法直接建唯一索引）。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{ID: "root-2", Path: "/library", CreatedAt: testNow})
	})
	if err == nil {
		t.Fatal("duplicate root path was accepted")
	}

	// Upsert 幂等：同 (root_id, rel_path) 只有一行。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		first, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src-1", RootID: "root-1", RelPath: "a/b", FileKind: domain.FileDir,
			SizeBytes: 10, MTimeNS: 1, Generation: 1, Status: domain.SourceActive,
			ScanGeneration: 1, CreatedAt: testNow, UpdatedAt: testNow,
		})
		if err != nil {
			return err
		}
		if first.ID != "src-1" {
			t.Fatalf("source id = %s", first.ID)
		}
		// 第二轮对账：同路径、内容变化，状态留空表示保留既有 active。
		second, err := tx.Sources().Upsert(ctx, domain.Source{
			ID: "src-ignored", RootID: "root-1", RelPath: "a/b", FileKind: domain.FileDir,
			SizeBytes: 20, MTimeNS: 2, Generation: 2, ContentDigest: "sha",
			ScanGeneration: 2, CreatedAt: testNow, UpdatedAt: testNow.Add(time.Minute),
		})
		if err != nil {
			return err
		}
		if second.ID != "src-1" || second.SizeBytes != 20 || second.Generation != 2 {
			t.Fatalf("upserted source = %+v, want updated src-1", second)
		}
		if second.Status != domain.SourceActive {
			t.Fatalf("status = %s, want preserved active", second.Status)
		}
		byPath, err := tx.Sources().ByPath(ctx, "root-1", "a/b")
		if err != nil {
			return err
		}
		if byPath.ID != "src-1" {
			t.Fatalf("by path = %s", byPath.ID)
		}
		list, err := tx.Sources().ListByRoot(ctx, "root-1")
		if err != nil {
			return err
		}
		if len(list) != 1 {
			t.Fatalf("sources = %d, want 1", len(list))
		}
		return nil
	}); err != nil {
		t.Fatalf("sources: %v", err)
	}

	// 完整对账后可标记未见来源为 missing。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		n, err := tx.Sources().MarkMissingNotSeen(ctx, "root-1", 3, testNow.Add(2*time.Minute))
		if err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("marked missing = %d, want 1", n)
		}
		// 幂等：已 missing 的不再计数。
		n, err = tx.Sources().MarkMissingNotSeen(ctx, "root-1", 3, testNow.Add(3*time.Minute))
		if err != nil {
			return err
		}
		if n != 0 {
			t.Fatalf("second mark = %d, want 0", n)
		}
		src, err := tx.Sources().Get(ctx, "src-1")
		if err != nil {
			return err
		}
		if src.Status != domain.SourceMissing {
			t.Fatalf("status = %s, want missing", src.Status)
		}
		if err := tx.Sources().SetStatus(ctx, "src-1", domain.SourceActive, testNow); err != nil {
			return err
		}
		if err := tx.Sources().SetStatus(ctx, "src-missing", domain.SourceActive, testNow); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("set status on missing source err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("mark missing: %v", err)
	}
}

func TestArtifactsAndAudit(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Revisions().Create(ctx, domain.ModelRevision{
			RevisionSummary: domain.RevisionSummary{ID: "rev-1", ModelID: "model-1", Generation: 1, CreatedAt: testNow},
			InputDigest:     "digest",
		}); err != nil {
			return err
		}
		artifacts := []domain.PreviewArtifact{
			{ID: "art-1", RevisionID: "rev-1", Kind: domain.ArtifactKindIR, MediaType: "application/json",
				SizeBytes: 100, Digest: "d1", RelPath: "ir/rev-1.json", CreatedAt: testNow},
			{ID: "art-2", RevisionID: "rev-1", Kind: "texture", MediaType: "image/png",
				SizeBytes: 200, Digest: "d2", RelPath: "tex/rev-1.png", CreatedAt: testNow},
		}
		if err := tx.Artifacts().Create(ctx, artifacts); err != nil {
			return err
		}
		// 幂等：同一 (revision, kind, digest) 重复登记不报错。
		if err := tx.Artifacts().Create(ctx, artifacts[:1]); err != nil {
			return err
		}
		list, err := tx.Artifacts().ListByRevision(ctx, "rev-1")
		if err != nil {
			return err
		}
		if len(list) != 2 {
			t.Fatalf("artifacts = %d, want 2", len(list))
		}
		got, err := tx.Artifacts().Get(ctx, "art-1")
		if err != nil {
			return err
		}
		if got.RelPath != "ir/rev-1.json" || got.MediaType != "application/json" {
			t.Fatalf("artifact = %+v", got)
		}
		if _, err := tx.Artifacts().Get(ctx, "art-missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing artifact err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("artifacts: %v", err)
	}

	// 审计：只增不改，最新在前。
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for i, at := range []time.Time{testNow, testNow.Add(time.Minute), testNow.Add(2 * time.Minute)} {
			if err := tx.Audit().Append(ctx, domain.AuditEvent{
				ID:          domain.AuditEventID("ev-" + string(rune('1'+i))),
				ActorUserID: "user-1", Action: "tag.policy.set",
				ObjectType: "tag", ObjectID: "tag-a", Detail: "groups=g1", At: at,
			}); err != nil {
				return err
			}
		}
		return tx.Audit().Append(ctx, domain.AuditEvent{
			ID: "ev-4", Action: "model.publish", ObjectType: "model", ObjectID: "model-1", At: testNow.Add(3 * time.Minute),
		})
	}); err != nil {
		t.Fatalf("audit append: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		page, err := tx.Audit().List(ctx, domain.AuditFilter{Limit: 2})
		if err != nil {
			return err
		}
		if len(page) != 2 {
			t.Fatalf("audit page = %d, want 2", len(page))
		}
		if page[0].ID != "ev-4" || page[1].ID != "ev-3" {
			t.Fatalf("audit order = %v, want newest first", []domain.AuditEventID{page[0].ID, page[1].ID})
		}
		next, err := tx.Audit().List(ctx, domain.AuditFilter{Limit: 2, AfterID: page[1].ID})
		if err != nil {
			return err
		}
		if len(next) != 2 || next[0].ID != "ev-2" || next[1].ID != "ev-1" {
			t.Fatalf("audit next page = %+v", next)
		}
		filtered, err := tx.Audit().List(ctx, domain.AuditFilter{Action: "tag.policy.set", Limit: 10})
		if err != nil {
			return err
		}
		if len(filtered) != 3 {
			t.Fatalf("audit filtered = %d, want 3", len(filtered))
		}
		since := testNow.Add(90 * time.Second)
		recent, err := tx.Audit().List(ctx, domain.AuditFilter{Since: &since, Limit: 10})
		if err != nil {
			return err
		}
		if len(recent) != 2 {
			t.Fatalf("audit since = %d, want 2", len(recent))
		}
		// 同一微秒的多条事件按 id ASC 稳定排序，游标不重不漏。
		if err := tx.Audit().Append(ctx, domain.AuditEvent{
			ID: "ev-5", Action: "same-instant", ObjectType: "tag", ObjectID: "tag-a", At: testNow.Add(3 * time.Minute),
		}); err != nil {
			return err
		}
		same, err := tx.Audit().List(ctx, domain.AuditFilter{Action: "same-instant", Limit: 10})
		if err != nil {
			return err
		}
		if len(same) != 1 || same[0].ID != "ev-5" {
			t.Fatalf("same-instant page = %+v", same)
		}
		// 游标指向不存在的事件 → ErrNotFound（与 sqlite 版一致）。
		if _, err := tx.Audit().List(ctx, domain.AuditFilter{AfterID: "ev-missing"}); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("missing cursor err = %v, want ErrNotFound", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("audit list: %v", err)
	}
}

func TestPreviewBindings(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil {
			return err
		}
		for _, id := range []domain.SourceID{"src-pkg", "src-plain"} {
			if _, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: id, RootID: "root", RelPath: string(id), FileKind: domain.FileZip,
				Status: domain.SourceActive, CreatedAt: testNow, UpdatedAt: testNow,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed bindings: %v", err)
	}

	bindings := db.Bindings()
	binding := domain.PreviewBinding{
		ID: "bind-1", PackageSourceID: "src-pkg", PlainSourceID: "src-plain",
		PackageDigest: "sha256:aaa", PackageVersion: "1.0", CreatedBy: "user-1", CreatedAt: testNow,
	}
	if err := bindings.Create(ctx, binding); err != nil {
		t.Fatalf("create binding: %v", err)
	}

	// 同一原包已有有效绑定 → 412 语义（唯一键冲突）。
	dup := binding
	dup.ID = "bind-2"
	if err := bindings.Create(ctx, dup); !errors.Is(err, domain.ErrPreconditionFailed) {
		t.Fatalf("duplicate binding err = %v, want ErrPreconditionFailed", err)
	}

	got, err := bindings.ByPackage(ctx, "src-pkg")
	if err != nil {
		t.Fatalf("binding by package: %v", err)
	}
	if got.ID != "bind-1" || !got.Active() || got.PackageDigest != "sha256:aaa" {
		t.Fatalf("binding = %+v", got)
	}

	list, err := bindings.List(ctx, 10)
	if err != nil {
		t.Fatalf("list bindings: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("bindings = %d, want 1", len(list))
	}

	// 摘要不匹配 ⇒ 失效并记录原因；再调用是幂等的（0 行）。
	n, err := bindings.InvalidateByPackageDigestMismatch(ctx, "src-pkg", "sha256:bbb", testNow.Add(time.Minute))
	if err != nil {
		t.Fatalf("invalidate by digest: %v", err)
	}
	if n != 1 {
		t.Fatalf("invalidated = %d, want 1", n)
	}
	got, err = bindings.Get(ctx, "bind-1")
	if err != nil {
		t.Fatalf("get binding: %v", err)
	}
	if got.Active() || got.InvalidReason != "PACKAGE_DIGEST_CHANGED" || got.InvalidatedAt == nil {
		t.Fatalf("binding after digest change = %+v", got)
	}
	if _, err := bindings.ByPackage(ctx, "src-pkg"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("by package after invalidation err = %v, want ErrNotFound", err)
	}
	n, err = bindings.InvalidateByPackageDigestMismatch(ctx, "src-pkg", "sha256:ccc", testNow.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("second invalidate: %v", err)
	}
	if n != 0 {
		t.Fatalf("second invalidate = %d, want 0", n)
	}

	// Invalidate 幂等；不存在才 404。
	if err := bindings.Invalidate(ctx, "bind-1", "ADMIN", testNow.Add(3*time.Minute)); err != nil {
		t.Fatalf("invalidate already-invalid binding: %v", err)
	}
	if err := bindings.Invalidate(ctx, "bind-missing", "ADMIN", testNow); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("invalidate missing err = %v, want ErrNotFound", err)
	}
}

// TestSourcesUpsertConcurrentWriters 锁定并发登记不出现 1213 死锁。
//
// 背景（2026-11-20 性能基线）：旧的「UPDATE 缺行 → INSERT」实现在 REPEATABLE READ 下
// 会对索引区间加间隙锁，4 个写者并发登记同根目录的不同路径时必现
// `Error 1213: Deadlock found`。改成单条 INSERT … ON DUPLICATE KEY UPDATE 后，
// 每个写者只锁自己那一行。
//
// 断言：全部成功、每个路径恰好一行、没有重复 ID。
func TestSourcesUpsertConcurrentWriters(t *testing.T) {
	db := openTestDB(t)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{ID: "root-c", Path: "/concurrent", CreatedAt: testNow})
	}); err != nil {
		t.Fatalf("create root: %v", err)
	}

	const writers = 8
	const perWriter = 12
	errs := make(chan error, writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				rel := fmt.Sprintf("w%d/m%d", w, i)
				err := db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
					_, err := tx.Sources().Upsert(ctx, domain.Source{
						ID:     domain.SourceID(fmt.Sprintf("src-%d-%d", w, i)),
						RootID: "root-c", RelPath: rel, FileKind: domain.FileDir,
						SizeBytes: 1, Generation: 1, Status: domain.SourcePending,
						ScanGeneration: 1, CreatedAt: testNow, UpdatedAt: testNow,
					})
					return err
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent upsert failed: %v", err)
	}

	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		list, err := tx.Sources().ListByRoot(ctx, "root-c")
		if err != nil {
			return err
		}
		if len(list) != writers*perWriter {
			t.Fatalf("sources = %d, want %d", len(list), writers*perWriter)
		}
		seen := map[domain.SourceID]bool{}
		for _, s := range list {
			if seen[s.ID] {
				t.Fatalf("duplicate source id %s", s.ID)
			}
			seen[s.ID] = true
		}
		return nil
	}); err != nil {
		t.Fatalf("verify: %v", err)
	}
}
