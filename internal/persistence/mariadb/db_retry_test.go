package mariadb

import (
	"context"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 事务重试策略的两条性质，都是"事后很难从行为上发现"的那一类，因此用用例钉死：
//
//  1. **次数**：`attempts` 从 3 提到 5 是实测结论（见 db.go 的 txRetryAttempts 注释与
//     docs/adr/0004 的测量表）。3 次档在 8 写手灌库时仍有 1.67% 的整事务失败，
//     而"失败"对调用方就是一次写入丢失（返回 500），没有第二次机会；
//  2. **抖动**：退避必须带随机量。没有抖动时 N 个输家同步睡、同步醒、再撞同一批行，
//     实测首轮死锁次数 72（无抖动）vs 43（有抖动）。这条性质用"多次调用取值不同"
//     来断言——写成固定睡 retry×base 也能通过次数用例，但通不过这里。

func TestWithTxGivesFiveAttempts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	calls := 0
	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		calls++
		if err := tx.Roots().Create(ctx, domain.Root{
			ID: "root-retry5", Path: "/retry5", CreatedAt: testNow,
		}); err != nil && !isDuplicateKey(err) {
			return err
		}
		if calls < 5 {
			return deadlockErr()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx: %v（4 次 1213 之后第 5 次必须还能重试）", err)
	}
	if calls != 5 {
		t.Fatalf("fn calls = %d, want 5（txRetryAttempts）", calls)
	}
	if txRetryAttempts != 5 {
		t.Fatalf("txRetryAttempts = %d, want 5（3 次档实测有 1.67%% 整事务失败）", txRetryAttempts)
	}
}

func TestWithTxStopsAfterAttemptsExhausted(t *testing.T) {
	db := openTestDB(t)
	calls := 0
	err := db.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		calls++
		return deadlockErr()
	})
	if err == nil {
		t.Fatal("WithTx 返回 nil，但每次尝试都撞死锁")
	}
	if !isDeadlock(err) {
		t.Fatalf("耗尽后应把最后一次的 1213 原样返回，实得 %v", err)
	}
	if calls != txRetryAttempts {
		t.Fatalf("fn calls = %d, want %d（不能多也不能少）", calls, txRetryAttempts)
	}
}

func TestTxRetryBackoffIsBoundedAndJittered(t *testing.T) {
	for retry := 1; retry <= 4; retry++ {
		lo := time.Duration(retry) * txRetryBaseDelay
		hi := lo + txRetryJitter
		seen := map[time.Duration]struct{}{}
		for i := 0; i < 200; i++ {
			d := txRetryBackoff(retry)
			if d < lo || d > hi {
				t.Fatalf("retry=%d 退避 %v 越界，应在 [%v, %v]（抖动只加不减，\n"+
					"否则第 1 次重试可能等 0ms，等于不抖）", retry, d, lo, hi)
			}
			seen[d] = struct{}{}
		}
		if len(seen) < 50 {
			t.Fatalf("retry=%d 的 200 次退避只有 %d 个不同取值：退避没有抖动，\n"+
				"并发输家会同步重撞（无抖动实测首轮死锁 72 次 vs 有抖动 43 次）", retry, len(seen))
		}
	}

	// retry < 1 视为 1（首次重试），不能变成 0 等待。
	lo := txRetryBaseDelay
	for i := 0; i < 50; i++ {
		if d := txRetryBackoff(0); d < lo {
			t.Fatalf("txRetryBackoff(0) = %v, want >= %v", d, lo)
		}
		if d := txRetryBackoff(-3); d < lo {
			t.Fatalf("txRetryBackoff(-3) = %v, want >= %v", d, lo)
		}
	}
}

// TestTxRetryJitterIsBoundedAtWorstCase：单次写请求最坏多付多少等待。
// 预算是"5 次尝试各失败一次"：10+20+30+40 = 100ms 加抖动 ≤ 40ms，即 ~140ms。
func TestTxRetryJitterIsBoundedAtWorstCase(t *testing.T) {
	var total time.Duration
	for retry := 1; retry < txRetryAttempts; retry++ {
		total += time.Duration(retry)*txRetryBaseDelay + txRetryJitter
	}
	if total > 200*time.Millisecond {
		t.Fatalf("最坏重试等待 %v 超过 200ms 预算（写请求的直接延迟）", total)
	}
	t.Logf("最坏重试等待 = %v（%d 次尝试）", total, txRetryAttempts)
}
