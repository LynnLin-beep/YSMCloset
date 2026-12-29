package mariadb

import (
	"context"
	"sync"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestFacetLimiterSnapshotsAreWhole 并发地调 SetFacetParallelism 与开事务，断言每个事务
// 拿到的都是**自洽**的一组（连接池在、信号量容量为正）。
//
// 为什么要有这条：三个成员（parallel/sem/pool）过去是各自写的字段，setter、Close 与
// "每次开事务的读者"之间没有同步——读者可能读到新的 sem 配旧的 pool，或读到已经 Close
// 的 pool（`sql: database is closed`）。现在它们装在一个 atomic 快照里整组替换，
// 读者拿不到半套。
//
// 说明：真正的数据竞争检测要靠 `-race`（本机无 gcc 跑不了，CI 的 cgo 环境会跑）。
// 这条用例钉的是**可观察**的一面：并发切换限额时，事务快照永远完整、查询不报错。
func TestFacetLimiterSnapshotsAreWhole(t *testing.T) {
	db := openTestDB(t)
	seedSyntheticGroups(t, db, 4, 3, 0, "")
	// 无授权组、viewer 角色：组头路径与现算路径都会走一遍（seedSyntheticGroups 造的
	// 版本都可见），足以让分面分批真的跑起来。
	vis := domain.VisibilityFilter{UserID: "limiter-viewer", Role: domain.RoleViewer,
		PolicyEpoch: 1, CatalogEpoch: 1}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			db.SetFacetParallelism(1 + i%4)
		}
	}()

	for i := 0; i < 100; i++ {
		if err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
			tx, ok := atx.(*tx)
			if !ok {
				t.Fatalf("unexpected Tx %T", atx)
			}
			if tx.pool == nil {
				t.Fatal("事务快照里的连接池为 nil：读者拿到了半套配置")
			}
			if cap(tx.facetSem) <= 0 {
				t.Fatal("事务快照里的信号量容量为 0：读者拿到了半套配置")
			}
			// 顺带跑一次真实的分面查询：并发切换限额不该让查询失败或错算。
			ids, _, _, err := tx.Models().ListRepresentativeIDs(ctx, vis, domain.SearchSpec{}, 0)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			if _, err := tx.Models().FacetCountsForModels(ctx, ids); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("第 %d 轮: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	// 收尾：把限额设回默认，避免影响同进程里其它用例（-count>1 时共享 DB 的只有本库）。
	db.SetFacetParallelism(0)
}
