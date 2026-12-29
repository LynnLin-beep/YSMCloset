package mariadb

import (
	"context"
	"errors"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestListUsersRejectsUnknownCursor 钉住"坏游标不许静默回第一页"。
//
// `WHERE id > ?` 对不存在的 ID 没有任何约束效果：随便写一个游标就能拿到第一页。
// 客户端因此会翻页翻回第一页并**无限循环**，或者把同一批账户重复追加两遍。
// 与审计/审核队列同一裁决：坏游标报 ErrNotFound（对外 404）。
func TestListUsersRejectsUnknownCursor(t *testing.T) {
	db := openTestDB(t)
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		for _, name := range []string{"aaa", "bbb"} {
			if err := tx.Identities().CreateUser(ctx, domain.User{
				ID: domain.UserID("usr_" + name), Username: name, PasswordHash: "x",
				Role: domain.RoleViewer, Active: true, RowVersion: 1,
				CreatedAt: testNow, UpdatedAt: testNow,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed users: %v", err)
	}

	var page1, page2 []domain.User
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		page1, err = tx.Identities().ListUsers(ctx, "", 1)
		return err
	}); err != nil {
		t.Fatalf("ListUsers(首页): %v", err)
	}
	if len(page1) != 1 {
		t.Fatalf("首页 %d 个，want 1", len(page1))
	}
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		var err error
		page2, err = tx.Identities().ListUsers(ctx, page1[0].ID, 10)
		return err
	}); err != nil {
		t.Fatalf("ListUsers(续页): %v", err)
	}
	if len(page2) != 1 || page2[0].ID == page1[0].ID {
		t.Fatalf("续页 = %v，want 另一个账户", page2)
	}

	var unknownErr error
	if err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, unknownErr = tx.Identities().ListUsers(ctx, "usr_nope", 10)
		return nil
	}); err != nil {
		t.Fatalf("withTx: %v", err)
	}
	if !errors.Is(unknownErr, domain.ErrNotFound) {
		t.Fatalf("坏游标 err = %v, want domain.ErrNotFound（静默回第一页会让客户端无限翻页）", unknownErr)
	}
}
