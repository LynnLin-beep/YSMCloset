package mariadb

import (
	"context"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件钉住「词元重写」的**写放大**与**锁足迹**：
//
// 症状（2026-11-30 现场）：并行灌库（ysmcloset-bench gen，4 写手 × 200 模型/事务）在
// model_terms 上 1213 死锁，`WithTx` 三次尝试全部撞死。InnoDB 死锁记录显示两方
// 同时在 PRIMARY 的 supremum 处等 X insert intention，各自又持有同一页上
// `model-0002600` 的一批 X 记录锁。
//
// 根因：`recomputeTerms` 无条件 `DELETE FROM model_terms WHERE model_id = ?` +
// 重新 INSERT 全部词元。DELETE 会在这段 PK 区间上加 next-key 锁，INSERT 又在索引
// 尾部要 insert intention —— 两个写手在相邻区间上正好互相卡住。
//
// 而这条重写在**根本不需要**的场合也在发生：
//   - 只改标签/备注（display_name 未变）→ 词元集不变，却整段重写；
//   - `reindexTagModels`：标签目前**不进词元表**（terms.go 文件头），这条路径
//     对每个带该标签的模型各做一次整段删插，纯属空转；
//   - 名字没变的重扫。
//
// 下面的用例是**确定性**的（不靠并发时序）：用 recordingQuerier 断言这些场合
// 一条 DELETE/INSERT 都不发。死锁本身不可稳定复现，但它唯一的驱动因素
// ——"无谓的删插带来的 next-key + insert-intention 锁"——在这里被钉死。

// 长名字：词元数量足够多，任何整段重写都会在 SQL 文本里留下明显痕迹。
const rewriteProbeName = "Hatsune Miku 初音ミク ミク"

func TestPatchTagOnlyDoesNotRewriteTermRows(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", rewriteProbeName, domain.ModelPublished)
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Create(ctx, domain.Tag{
			ID: "tag-1", Type: domain.TagCustom, Name: "Favorite", Canonical: "favorite",
		})
	})
	if err != nil {
		t.Fatalf("seed tag: %v", err)
	}

	rec := &recordingQuerier{}
	err = withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = mtx.q
		repo := &modelRepo{q: rec}
		// 只加标签：display_name / search_key 都没动，词元集必然不变。
		_, err := repo.PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{AddTags: []domain.TagID{"tag-1"}}, testNow)
		return err
	})
	if err != nil {
		t.Fatalf("patch tag: %v", err)
	}

	if n := rec.countMatching("DELETE FROM model_terms"); n != 0 {
		t.Fatalf("只改标签却发了 %d 条 DELETE FROM model_terms（应 0 条：词元集没变，\n"+
			"这段删插在 model_terms 的 PK 区间上加 next-key 锁，是并行写死锁的驱动因素）", n)
	}
	if n := rec.countMatching("INSERT INTO model_terms"); n != 0 {
		t.Fatalf("只改标签却发了 %d 条 INSERT INTO model_terms（应 0 条）", n)
	}

	// 词元仍然是「按当前行重算」的结果——早退出不是"跳过维护"，是"确认无变化"。
	assertTermSetMatchesRecompute(t, db, "model-1")
}

// TestReindexTagModelsDoesNotRewriteTermRows：标签不进词元表，这条路径对每个
// 带该标签的模型都应变成「读一遍、确认无变化」，不能整段删插。
func TestReindexTagModelsDoesNotRewriteTermRows(t *testing.T) {
	db := openTestDB(t)
	for _, id := range []domain.ModelID{"model-1", "model-2", "model-3"} {
		seedModel(t, db, id, rewriteProbeName+" "+string(id), domain.ModelPublished)
	}
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Tags().Create(ctx, domain.Tag{
			ID: "tag-1", Type: domain.TagCustom, Name: "Favorite", Canonical: "favorite",
		}); err != nil {
			return err
		}
		for _, id := range []domain.ModelID{"model-1", "model-2", "model-3"} {
			// 标签只经 PatchMetadata 挂（与生产同一条路径）。
			if _, err := tx.Models().PatchMetadata(ctx, id, 1,
				domain.MetadataPatch{AddTags: []domain.TagID{"tag-1"}}, testNow); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := &recordingQuerier{}
	err = withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = mtx.q
		return reindexTagModels(ctx, rec, "tag-1")
	})
	if err != nil {
		t.Fatalf("reindex tag: %v", err)
	}
	if n := rec.countMatching("DELETE FROM model_terms"); n != 0 {
		t.Fatalf("标签重索引发了 %d 条 DELETE FROM model_terms（标签不进词元表，应 0 条）", n)
	}
	if n := rec.countMatching("INSERT INTO model_terms"); n != 0 {
		t.Fatalf("标签重索引发了 %d 条 INSERT INTO model_terms（应 0 条）", n)
	}
}

// TestRecomputeTermsWritesOnlyDelta：名字**真的**变了时，只写差集——
// 追加一个词不应删掉任何旧词元，只补新增的那些。
func TestRecomputeTermsWritesOnlyDelta(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	before := readTermSet(t, db, "model-1")
	addedName := "Miku Hatsune"
	rec := &recordingQuerier{}
	err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = mtx.q
		repo := &modelRepo{q: rec}
		_, err := repo.PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{DisplayName: &addedName}, testNow)
		return err
	})
	if err != nil {
		t.Fatalf("patch name: %v", err)
	}

	after := readTermSet(t, db, "model-1")
	removed, added := diffTermSets(before, after)
	if len(removed) != 0 {
		t.Fatalf("追加一个词却删掉了 %d 个旧词元（应 0 个）: %v", len(removed), removed)
	}
	if len(added) == 0 {
		t.Fatalf("名字变了却没有新增词元（before=%v after=%v）", before, after)
	}
	if got := maxTermRowsWritten(rec); got > len(added) {
		t.Fatalf("写入 %d 行词元，但差集只有 %d 行（整段重写）", got, len(added))
	}
	assertTermSetMatchesRecompute(t, db, "model-1")
}

// TestRecomputeTermsFullReplaceKeepsSetExact：显示名整体换掉（无公共词）时删净旧集、
// 只留新集——差集不能把旧词元漏在表里，否则会命中旧关键词。
//
// 两段式是为了钉住一条**有意的**设计取舍（terms.go 文件头的 termsForRow 注释）：
// 只改显示名、search_key 还没重算时，旧检索键继续命中（"改名后不会立刻搜不到"）；
// 等应用层调 UpdateSearchKey 之后，旧词元才随之消失。
func TestRecomputeTermsFullReplaceKeepsSetExact(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	newName := "Rin"
	// 第一步：只改显示名。
	err := withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, "model-1", 1,
			domain.MetadataPatch{DisplayName: &newName}, testNow)
		return err
	})
	if err != nil {
		t.Fatalf("patch name: %v", err)
	}
	assertTermSetMatchesRecompute(t, db, "model-1")
	if !containsTerm(readTermSet(t, db, "model-1"), "mi") {
		t.Fatalf("显示名改了但 search_key 还是旧的：旧检索键的词元不该消失（否则改名后立刻搜不到）")
	}

	// 第二步：应用层重算检索键——旧词元这时必须全部消失。
	err = withTx(t, db, func(ctx context.Context, tx app.Tx) error {
		return tx.Models().UpdateSearchKey(ctx, "model-1", normalizeKey(newName))
	})
	if err != nil {
		t.Fatalf("update search key: %v", err)
	}
	assertTermSetMatchesRecompute(t, db, "model-1")
	for _, term := range readTermSet(t, db, "model-1") {
		if term == "miku" || term == "mi" || term == "ik" || term == "ku" {
			t.Fatalf("旧词元 %q 残留在表里（会命中旧关键词）", term)
		}
	}
}

// containsTerm 在有序词元集里做二分查找。
func containsTerm(terms []string, want string) bool {
	lo, hi := 0, len(terms)
	for lo < hi {
		mid := (lo + hi) / 2
		switch {
		case terms[mid] == want:
			return true
		case terms[mid] < want:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return false
}

// TestCreateDoesNotRewriteExistingTerms：新建路径也不该"先删后插"——
// 新模型本来没有词元行，删除语句是纯浪费（且给 PK 区间加锁）。
func TestCreateDoesNotRewriteExistingTerms(t *testing.T) {
	db := openTestDB(t)
	seedModel(t, db, "model-1", "Miku", domain.ModelPublished)

	rec := &recordingQuerier{}
	err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		rec.querier = mtx.q
		return recomputeTerms(ctx, rec, "model-1")
	})
	if err != nil {
		t.Fatalf("recompute: %v", err)
	}
	if n := rec.countMatching("DELETE FROM model_terms"); n != 0 {
		t.Fatalf("词元未变却发了 %d 条 DELETE FROM model_terms", n)
	}
	if n := rec.countMatching("INSERT INTO model_terms"); n != 0 {
		t.Fatalf("词元未变却发了 %d 条 INSERT INTO model_terms", n)
	}
}

// ---- 断言辅助 -------------------------------------------------------------

// readTermSet 读出表里的词元（已排序，与 termSetForText 的输出口径一致）。
func readTermSet(t *testing.T, db *DB, id domain.ModelID) []string {
	t.Helper()
	var out []string
	err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		var err error
		out, err = readExistingTerms(ctx, mtx.q, id)
		return err
	})
	if err != nil {
		t.Fatalf("read term set: %v", err)
	}
	return out
}

// assertTermSetMatchesRecompute 断言「表里的词元 == 按当前行重算的词元」。
// 这是 recomputeTerms 唯一的不变量：早退出可以，留下漂移不行。
func assertTermSetMatchesRecompute(t *testing.T, db *DB, id domain.ModelID) {
	t.Helper()
	var want, got []string
	err := withTx(t, db, func(ctx context.Context, atx app.Tx) error {
		mtx, ok := atx.(*tx)
		if !ok {
			t.Fatalf("unexpected Tx implementation %T", atx)
		}
		var displayName, searchKey string
		if err := mtx.q.QueryRowContext(ctx,
			`SELECT display_name, search_key FROM models WHERE id = ?`, id).Scan(&displayName, &searchKey); err != nil {
			return err
		}
		want = termsForRow(displayName, searchKey)
		var err error
		got, err = readExistingTerms(ctx, mtx.q, id)
		return err
	})
	if err != nil {
		t.Fatalf("assert term set: %v", err)
	}
	if len(want) != len(got) {
		t.Fatalf("词元集大小 %d != 重算值 %d\n got=%v\nwant=%v", len(got), len(want), got, want)
	}
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("词元集第 %d 项 %q != 重算值 %q\n got=%v\nwant=%v", i, got[i], want[i], got, want)
		}
	}
}

// maxTermRowsWritten 从录到的语句里估算「最多写了多少行词元」：
// INSERT 的占位符 / 2（每行 (?, ?)），DELETE 的占位符 - 1（首个是 model_id）。
func maxTermRowsWritten(rec *recordingQuerier) int {
	worst := 0
	for _, q := range rec.queries {
		switch {
		case strings.HasPrefix(q, "INSERT INTO model_terms"):
			if n := strings.Count(q, "?") / 2; n > worst {
				worst = n
			}
		case strings.HasPrefix(q, "DELETE FROM model_terms"):
			if n := strings.Count(q, "?") - 1; n > worst {
				worst = n
			}
		}
	}
	return worst
}
