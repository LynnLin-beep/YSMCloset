package mariadb

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件钉住「分面分批并行」的两条性质：
//
//  1. **并行不改变结果**：同一组 id，分别在 1/2/4 并发下算，结果必须逐字段相同
//     （并行只是把同一批 SQL 摊开跑，跨批相加仍在最后做一次）；
//  2. **并行不乱序**：适配器输出按 (type,name,tagId) 确定性排序——缓存指纹与
//     对照用例都依赖"同一份数据两次调用逐字节相同"。
//
// 为什么必须有这组用例（而不是靠端到端等价用例）：并行只在"超过一批"（>1000 个代表）
// 且连接池可用时才启用。小数据集/用例假件永远走串行分支，并行分支在等价用例里
// **一次都不会执行**——那正是"用例绿但线上换了路径"的典型形状。
//
// 用一个真实库上的中等数据集（不是假件）来测：并行要走的是真实的
// pool/goroutine 路径，假件（&modelRepo{q: rec}）的 pool 是 nil，会直接退化成串行。

func TestFacetCountsParallelMatchesSerial(t *testing.T) {
	db := openTestDB(t)

	// 造 >2 批的规模：2,400 个模型、每个 3 个标签，其中若干标签跨批重复出现
	// （跨批相加的回归防线），另有只在单批出现的标签。
	const models = 2400
	ids := make([]domain.ModelID, 0, models)
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		tags := []domain.TagID{"tag-shared", "tag-first", "tag-last"}
		for _, id := range tags {
			if err := tx.Tags().Create(ctx, domain.Tag{
				ID: id, Type: domain.TagCustom, Name: string(id), Canonical: string(id),
			}); err != nil {
				return err
			}
		}
		for i := 0; i < models; i++ {
			id := domain.ModelID(fmt.Sprintf("pm-%05d", i))
			if err := tx.Roots().Create(ctx, domain.Root{ID: "root", Path: "/library", CreatedAt: testNow}); err != nil &&
				!isDuplicateKey(err) {
				return err
			}
			src, err := tx.Sources().Upsert(ctx, domain.Source{
				ID: domain.SourceID("src-" + string(id)), RootID: "root", RelPath: string(id),
				FileKind: domain.FileDir, Status: domain.SourceActive,
				CreatedAt: testNow, UpdatedAt: testNow,
			})
			if err != nil {
				return err
			}
			if _, err := tx.Models().Create(ctx, domain.Model{
				ID: id, SourceID: src.ID, DisplayName: fmt.Sprintf("model %d", i),
				State: domain.ModelPublished, CreatedAt: testNow, UpdatedAt: testNow,
			}); err != nil {
				return err
			}
			add := []domain.TagID{"tag-shared"}
			if i < 1200 {
				add = append(add, "tag-first")
			} else {
				add = append(add, "tag-last")
			}
			if _, err := tx.Models().PatchMetadata(ctx, id, 1,
				domain.MetadataPatch{AddTags: add}, testNow); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if want := 3; (len(ids)+facetChunk-1)/facetChunk != want {
		t.Fatalf("批数 = %d, want %d（用例要覆盖多批）", (len(ids)+facetChunk-1)/facetChunk, want)
	}

	run := func() ([]domain.FacetCount, error) {
		var out []domain.FacetCount
		err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
			var err error
			out, err = tx.Models().FacetCountsForModels(ctx, ids)
			return err
		})
		return out, err
	}

	db.SetFacetParallelism(1) // 串行（与旧版逐字节相同）
	serial, err := run()
	if err != nil {
		t.Fatalf("串行: %v", err)
	}

	for _, n := range []int{2, 4} {
		db.SetFacetParallelism(n)
		got, err := run()
		if err != nil {
			t.Fatalf("并发 %d: %v", n, err)
		}
		if !reflect.DeepEqual(got, serial) {
			t.Fatalf("并发 %d 与串行结果不同:\n par = %+v\n ser = %+v", n, got, serial)
		}
	}

	// 确定性：同一并发下两次调用逐字节相同。
	db.SetFacetParallelism(4)
	again, err := run()
	if err != nil {
		t.Fatalf("第二次: %v", err)
	}
	if !reflect.DeepEqual(again, serial) {
		t.Fatalf("同一份数据两次并行调用结果不同（输出必须确定性排序）")
	}

	// 跨批相加：tag-shared 出现在全部 2,400 个模型里（三批各一段）。
	byID := map[domain.TagID]int{}
	for _, c := range serial {
		byID[c.TagID] = c.Count
	}
	for _, tc := range []struct {
		tag  domain.TagID
		want int
	}{
		{"tag-shared", models},
		{"tag-first", 1200},
		{"tag-last", 1200},
	} {
		if got := byID[tc.tag]; got != tc.want {
			t.Fatalf("%s = %d, want %d（跨批必须相加，不能覆盖）", tc.tag, got, tc.want)
		}
	}
}

// TestFacetCountsParallelFallsBackWithoutPool：没有池/信号量时（例如用例直接构造的
// &modelRepo{q: rec}）必须走串行分支且结果一致——否则适配器层的形状用例会静默
// 变成"跑在另一条路径上"。
func TestFacetCountsParallelFallsBackWithoutPool(t *testing.T) {
	f := newSuggestGroupFixture(t)
	ids := []domain.ModelID{"ghost-1"}
	err := withTx(t, f.db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		// 手搭一个只有 q 的 repo：pool/facetSem 都是 nil。
		if _, err := (&modelRepo{q: mtx.q}).FacetCountsForModels(ctx, ids); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("FacetCountsForModels: %v", err)
	}
}

// TestFacetFanoutSurvivesSaturatedTxPool 是**连接池安全**用例（不是性能用例）。
//
// 并行批在调用方**持有事务**时发出。若并行批从主事务池借连接，就会形成环：
// 每个重建都攥着一条事务连接、又都在等一条空闲连接。池没有超时，结果是挂死。
// 这里把主池压到 1 条连接、在**已持有**这条连接的事务里跑一次多批分面：
// 用独立的分面池就能返回，共用一个池就会等到 ctx 超时（用例失败并说明原因）。
func TestFacetFanoutSurvivesSaturatedTxPool(t *testing.T) {
	db := openTestDB(t)

	// 主池压到 1 条（事务池），分面池保持默认 4。
	db.sql.SetMaxOpenConns(1)
	db.sql.SetMaxIdleConns(1)
	defer func() {
		db.sql.SetMaxOpenConns(maxOpenConns)
		db.sql.SetMaxIdleConns(maxIdleConns)
	}()

	ids := make([]domain.ModelID, 0, 1201)
	for i := 0; i < 1201; i++ { // 2 批：跨过 facetChunk
		ids = append(ids, domain.ModelID(fmt.Sprintf("ghost-%05d", i)))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := db.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		// 此刻主池唯一的连接被这个事务占着。
		_, err := tx.Models().FacetCountsForModels(ctx, ids)
		return err
	})
	if err != nil {
		t.Fatalf("主池被事务占满时多批分面失败：%v\n"+
			"（并行批必须走独立的分面池；借用主池会与持有事务的请求互相等待）", err)
	}

	if got := db.FacetPoolStats().MaxOpenConnections; got != defaultFacetParallelism {
		t.Fatalf("分面池容量 = %d, want %d", got, defaultFacetParallelism)
	}
}
