package acceptance

// 代表 id 快照（设计稿 §11）的端到端验收：**快照偏旧也不能越过 ACL**。
//
// 为什么这条必须走真 HTTP + 真库 + 进程内真实缓存：
//   - 快照是**进程内状态**（LRU + TTL），只有同一进程里连发两次请求才谈得上"命中"；
//   - 安全断言同时依赖三件事：真实可见性谓词、真实快照、真实按 id 回表——任一处换假件
//     都能"看起来对"；
//   - "行数不匹配 ⇒ 失效回源"（§11.2 第 4 步）只有让一行**真的**变成不可见才测得到，
//     而且必须**不 bump 代次**（模拟漏 bump），否则测的是"代次失效"（早已有用例），
//     测不到那层纵深防御。
//
// 关键手法：改 ACL 必须用**裸 SQL**。生产写入路径在适配器里就地 bump 代次——
// `Models().PatchMetadata`（挂标签）→ `BumpCatalog`、`Policies().Set`（设允许组）→
// `BumpPolicy`（见 mariadb/models.go、mariadb/policies.go）——也就是说正常路径根本漏不了
// bump；§11.2 第 4 步防的正是**绕开这些路径**的变化（直改库，或将来某条忘记 bump 的新写入）。
// 因此本文件用 `tagRestrictedRaw` 直写三张表，并**断言两份代次没变**，那才是"这次变化没被
// 代次覆盖"的证明。

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// snapshotQuery 是两条用例共用的检索串：预热、命中、回源必须打**同一个键**
// （键含关键词/筛选/收敛模式，改一个字就不是同一份快照了）。
const snapshotQuery = "?limit=10"

// snapshotFixture 是「一组 + 一个未分组」的现场：
//
//	组「模型」：模型_1.0 / _1.9 / _1.10（代表 = 1.10，可见版本数 3）
//	未分组：独立（自成一组，版本数 1）
//
// 两组而不是一组：隐藏代表版本后**组数不变**（1.9 顶上），于是"总数没变、代表变了、
// 版本数从 3 降到 2"这三件事可以分开断言——只留一组的话，总数变化会掩盖代表版本的变化。
type snapshotFixture struct {
	e      *env
	admin  *session
	viewer *session

	repID  domain.ModelID // 组「模型」的代表版本（1.10）
	midID  domain.ModelID // 1.9（隐藏代表后它会顶上）
	oldID  domain.ModelID // 1.0
	soloID domain.ModelID // 未分组的「独立」

	readers domain.GroupID // 读用户所在组（只做可见性签名，不代表授权）
	others  domain.GroupID // 受限标签的允许组（读用户不在其中）
	rating  domain.TagID
}

// seedSnapshotFixture 用真实扫描 + 真实审核造出上面的现场。
func seedSnapshotFixture(t *testing.T, e *env) *snapshotFixture {
	t.Helper()
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	f := &snapshotFixture{
		e:       e,
		admin:   admin,
		readers: e.seedGroup("snapshot-readers"),
		others:  e.seedGroup("snapshot-others"),
		rating:  e.seedTag("snapshot-all-ages", domain.TagRating),
	}
	// 读用户：普通 viewer，只属于 readers。管理员没有组，因此两者可见集不同（不同缓存键）。
	e.seedUser("snapshot-viewer", "viewer-password-123", domain.RoleViewer, "snapshot-readers")
	f.viewer = e.login("snapshot-viewer", "viewer-password-123")

	root := t.TempDir()
	for _, label := range []string{"1.0", "1.9", "1.10"} {
		writePlainModelDir(t, filepath.Join(root, "模型_"+label))
	}
	writePlainModelDir(t, filepath.Join(root, "独立"))
	createRootAndScan(t, e, admin, root)
	waitReviews(t, admin, 4)
	e.approvePending(t, admin, f.rating)

	// 用**逐版本**列表取 ID：收敛列表只给代表版本，拿不到 1.0/1.9。
	for _, it := range listModels(t, admin, "?grouped=false&limit=50") {
		switch it.VersionLabel {
		case "1.10":
			f.repID = it.ID
		case "1.9":
			f.midID = it.ID
		case "1.0":
			f.oldID = it.ID
		case "":
			f.soloID = it.ID
		}
	}
	// 装置先自证：否则后面的断言都建立在错数据上（"看起来合理"毫无价值）。
	for _, want := range []domain.ModelID{f.repID, f.midID, f.oldID, f.soloID} {
		if want == "" {
			t.Fatalf("装置不成立：缺少某个版本（现有版本号 %v，显示名 %v）",
				labelsOfModels(t, admin), displayNames(listModels(t, admin, "?grouped=false&limit=50")))
		}
	}

	// 等作业队列排空再返回：审核通过之后还可能跟着发布/预览等后台作业，它们完成时会
	// bump catalogEpoch。若不断言"队列已空"，用例的"预热 → 命中 → 改 ACL"三段之间可能被
	// 一次代次变化打断，那时测到的就不是"快照失效"而是"缓存未命中"。
	e.waitJobsIdle(t, "造快照现场")

	grouped := listModels(t, admin, snapshotQuery)
	if len(grouped) != 2 {
		t.Fatalf("装置不成立：收敛后应 2 条（一组 + 未分组），实际 %d 条：%v",
			len(grouped), fingerprints(grouped))
	}
	return f
}

// search 以读用户身份取一页（默认收敛模式）。
func (f *snapshotFixture) search(t *testing.T, query string) domain.SearchResult {
	t.Helper()
	var page domain.SearchResult
	f.viewer.GetJSON("/api/v1/models"+query, &page).mustStatus(t, http.StatusOK, "列表 "+query)
	return page
}

// hideRepresentative 把组「模型」的代表版本挡在读用户之外，且**不动任何代次**。
//
// 三步：建受限标签（只有策略行会让标签变成"受限"，见 sqlite/visibility.go 的口径）→
// 允许组设为 others（读用户不在其中）→ 把标签挂到代表版本上。后两步是裸 SQL，
// 理由见文件头：走端口会顺带 bump 代次，那就测不到行数校验了。
//
// 函数末尾断言两份代次**没变**：这是"本次可见性变化确实没被代次覆盖"的证据，
// 也是本用例区别于既有"撤权后 409/列表为空"用例的地方。
func (f *snapshotFixture) hideRepresentative(t *testing.T) {
	t.Helper()
	before := f.e.epochs(t)
	restricted := f.e.seedTag("snapshot-restricted", domain.TagCustom)
	f.tagRestrictedRaw(t, restricted)
	if got := f.e.epochs(t); got != before {
		t.Fatalf("模拟漏 bump 失败：代次 %v → %v（用例会退化成"+
			"「代次失效」，测不到 §11.2 第 4 步的行数校验）", before, got)
	}
}

// tagRestrictedRaw 直写 tag_policies / tag_policy_groups / model_tags，不经任何端口。
//
// 等价于"有人直接改了库"：可见集立刻变化，而 catalogEpoch/policyEpoch 一动不动。
func (f *snapshotFixture) tagRestrictedRaw(t *testing.T, tagID domain.TagID) {
	t.Helper()
	db, err := sql.Open("mysql", f.e.dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().UnixMicro()
	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO tag_policies (tag_id, updated_at) VALUES (?, ?)
		  ON DUPLICATE KEY UPDATE updated_at = ?`, []any{string(tagID), now, now}},
		{`INSERT INTO tag_policy_groups (tag_id, group_id) VALUES (?, ?)
		  ON DUPLICATE KEY UPDATE tag_id = tag_id`, []any{string(tagID), string(f.others)}},
		{`INSERT INTO model_tags (model_id, tag_id) VALUES (?, ?)
		  ON DUPLICATE KEY UPDATE model_id = model_id`, []any{string(f.repID), string(tagID)}},
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s.query, s.args...); err != nil {
			t.Fatalf("raw acl write %q: %v", s.query, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit raw acl write: %v", err)
	}
}

// bumpCatalogEpoch 手动推进目录代次（模拟"正确 bump"的那条路径）。
//
// 用途：把"回源路径"的答案拿到手做逐字段对照。这里只推进代次、不改数据，
// 因此两份响应之间唯一的差别是"这份答案来自缓存还是来自整查"。
func (f *snapshotFixture) bumpCatalogEpoch(t *testing.T) {
	t.Helper()
	if err := f.e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		return tx.Settings().BumpCatalog(ctx, domain.Time(time.Now().UTC()))
	}); err != nil {
		t.Fatalf("bump catalog epoch: %v", err)
	}
}

// snapshotBytes 取代表 id 快照缓存的当前占用（0 = 一份都没有）。
func (f *snapshotFixture) snapshotBytes() int64 {
	_, _, _, bytes := f.e.rt.App.SnapshotStats()
	return bytes
}

// epochs 读当前 (policyEpoch, catalogEpoch)：用例要证明"这次变化确实没被代次覆盖"。
func (e *env) epochs(t *testing.T) [2]int64 {
	t.Helper()
	var out [2]int64
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		pe, ce, err := tx.Settings().Epochs(ctx)
		out = [2]int64{pe, ce}
		return err
	}); err != nil {
		t.Fatalf("read epochs: %v", err)
	}
	return out
}

// TestSnapshotDoesNotLeakWhenRepresentativeBecomeInvisible 是 §11 的核心安全验收。
//
// 步骤：
//  1. 预热：两次同样的请求，第二次必须走**快照命中**（用 SnapshotStats 自证）；
//  2. 把代表版本挡掉，**不 bump 代次**（快照还剩最多 30 s TTL，正是最危险的窗口）；
//  3. 同一请求再发：该行必须不在 items 里，整页与"回源路径"逐字段相等。
//
// 变异自检（已实测）：把 app 层命中路径的行数校验去掉（取不回就跳过），
// 本用例第一步断言就会红——命中路径会返回一份**缺一行**的页。
func TestSnapshotDoesNotLeakWhenRepresentativeBecomeInvisible(t *testing.T) {
	e := newEnv(t)
	f := seedSnapshotFixture(t, e)

	// 1) 预热 + 命中自证。第一次请求是 miss（建快照），第二次才是命中。
	warm := f.search(t, snapshotQuery)
	if got := summaryIDsOf(warm.Items); len(got) != 2 {
		t.Fatalf("预热列表 = %v, want 2 条（一组 + 未分组）", got)
	}
	if !containsID(warm.Items, f.repID) {
		t.Fatalf("预热列表里没有代表版本 %s：%v", f.repID, fingerprints(warm.Items))
	}
	if got := versionCountOf(warm.Items, f.repID); got != 3 {
		t.Fatalf("预热时代表版本的 versionCount = %d, want 3", got)
	}
	if f.snapshotBytes() == 0 {
		t.Fatalf("预热后没有建出代表 id 快照（SnapshotStats.bytes=0）")
	}
	hitsBefore := snapshotHits(e)
	warmHit := f.search(t, snapshotQuery)
	if !reflect.DeepEqual(warm.Items, warmHit.Items) || warm.TotalEstimate != warmHit.TotalEstimate {
		t.Fatalf("命中路径与预热结果不一致:\n got %v\nwant %v",
			fingerprints(warmHit.Items), fingerprints(warm.Items))
	}
	if got := snapshotHits(e); got <= hitsBefore {
		t.Fatalf("第二次请求没有命中快照（hits %d → %d）：用例前提不成立，后面的断言测不到东西",
			hitsBefore, got)
	}

	// 2) 挡掉代表版本，**不 bump 代次**（函数内部会断言代次没变）。
	f.hideRepresentative(t)
	if f.snapshotBytes() == 0 {
		t.Fatalf("改 ACL 把快照弄没了（bytes=0）：本用例要的是" +
			"「快照还在、但它已经偏旧」这个最危险的组合")
	}

	// 3) 同一请求再发：命中路径必须自己发现"有 id 取不回"并回源。
	hitsBefore = snapshotHits(e)
	got := f.search(t, snapshotQuery)
	if containsID(got.Items, f.repID) {
		t.Fatalf("命中路径返回了刚被挡掉的行 %s：%v", f.repID, fingerprints(got.Items))
	}
	if !containsID(got.Items, f.midID) {
		t.Fatalf("组「模型」的代表没有退回 1.9：%v", fingerprints(got.Items))
	}
	if n := versionCountOf(got.Items, f.midID); n != 2 {
		t.Fatalf("1.9 的 versionCount = %d, want 2（被挡掉的 1.10 不计数）", n)
	}
	if got.TotalEstimate != 2 {
		t.Fatalf("totalEstimate = %d, want 2（组数不变：组「模型」还有 1.9）", got.TotalEstimate)
	}
	// 快照确实被**用到**了（命中一次），随后因行数不匹配被丢弃并重建：
	// 这是"失效回源"与"根本没命中"的区别，也是本用例的牙。
	if snapshotHits(e) <= hitsBefore {
		t.Fatalf("本次请求没有命中快照（hits 未增长）：没有走到 §11.2 第 4 步")
	}
	if f.snapshotBytes() == 0 {
		t.Fatalf("失效回源后没有重建成新快照（SnapshotStats.bytes=0）")
	}

	// 4) 权威口径：推进代次后整查一次（同一份数据、同一个库，因此可以逐字段比）。
	f.bumpCatalogEpoch(t)
	ref := f.search(t, snapshotQuery)
	if !reflect.DeepEqual(got.Items, ref.Items) {
		t.Fatalf("命中路径与回源路径的 Items 不一致:\n got %v\nwant %v",
			fingerprints(got.Items), fingerprints(ref.Items))
	}
	if got.TotalEstimate != ref.TotalEstimate {
		t.Fatalf("totalEstimate = %d, want %d（命中与回源必须同数）",
			got.TotalEstimate, ref.TotalEstimate)
	}
	if !reflect.DeepEqual(got.Facets, ref.Facets) {
		t.Fatalf("分面不一致:\n got %+v\nwant %+v", got.Facets, ref.Facets)
	}
}

// TestSnapshotMatchesUncachedInstance 用**关缓存实例**（YSMCLOSET_CACHE_DISABLED=1）做同一场景的
// 对照：两个进程内的缓存开关不同、数据相同 → 规范化后的列表与总数必须逐字段相等。
//
// 为什么还要两个实例：上条用例比的是"同一实例的命中页 vs 回源页"，它证明不了
// "缓存有没有改变**对外**语义"——同一实例的两次响应共享同一份实现。这里换一个
// 缓存被真正关闭的实例，语义漂移无处可藏。
//
// 模型 ID 是每个库各自生成的随机 ULID，因此比较**规范化投影**（显示名/组键/版本号/
// 版本排序键/版本数/状态）+ 顺序 + 总数；ID 与 updatedAt 本身不参与比较
// （前者天然不同，后者是墙钟时间）。
func TestSnapshotMatchesUncachedInstance(t *testing.T) {
	// 顺序很关键：先建"缓存开"的实例，再设开关建"缓存关"的实例
	// （wire.Build 在构建时读环境变量，见 wire.CacheConfig）。
	cachedEnv := newEnv(t)
	cached := seedSnapshotFixture(t, cachedEnv)
	cached.search(t, snapshotQuery) // 预热：建立快照
	cached.hideRepresentative(t)
	withCache := cached.search(t, snapshotQuery)

	t.Setenv("YSMCLOSET_CACHE_DISABLED", "1")
	plainEnv := newEnv(t)
	plain := seedSnapshotFixture(t, plainEnv)
	// 关缓存实例不需要预热：它每次都整查，本身就是"回源路径"。
	plain.hideRepresentative(t)
	withoutCache := plain.search(t, snapshotQuery)

	// 自证开关生效：否则这就是"缓存对缓存"，什么也没证明。
	if _, _, _, bytes := plainEnv.rt.App.SnapshotStats(); bytes != 0 {
		t.Fatalf("YSMCLOSET_CACHE_DISABLED=1 的实例仍然建了 id 快照（bytes=%d）：对照前提不成立", bytes)
	}
	if _, _, _, bytes := cachedEnv.rt.App.SnapshotStats(); bytes == 0 {
		t.Fatalf("缓存实例没有快照（bytes=0）：对照前提不成立")
	}

	if len(withCache.Items) == 0 || len(withoutCache.Items) == 0 {
		t.Fatalf("两个实例都返回了空列表（缓存 %d 条 / 关缓存 %d 条）",
			len(withCache.Items), len(withoutCache.Items))
	}
	if !containsID(withCache.Items, cached.midID) {
		t.Fatalf("缓存实例里组「模型」的代表不是 1.9：%v", fingerprints(withCache.Items))
	}
	got := projectRows(withCache.Items)
	want := projectRows(withoutCache.Items)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("缓存实例与关缓存实例的列表不一致:\n got %+v\nwant %+v", got, want)
	}
	if withCache.TotalEstimate != withoutCache.TotalEstimate {
		t.Fatalf("totalEstimate = %d, want %d（关缓存实例）",
			withCache.TotalEstimate, withoutCache.TotalEstimate)
	}
}

// ---- 本文件内的小工具（不改动既有辅助，避免影响其它验收用例）----

// snapshotHits 返回代表 id 快照的累计命中数（快照缓存与分面缓存分开统计）。
func snapshotHits(e *env) int64 {
	hits, _, _, _ := e.rt.App.SnapshotStats()
	return hits
}

// containsID 报告列表里是否有该模型。
func containsID(items []domain.ModelSummary, id domain.ModelID) bool {
	for _, it := range items {
		if it.ID == id {
			return true
		}
	}
	return false
}

// versionCountOf 返回列表里某条模型的 versionCount（找不到返回 -1）。
func versionCountOf(items []domain.ModelSummary, id domain.ModelID) int {
	for _, it := range items {
		if it.ID == id {
			return it.VersionCount
		}
	}
	return -1
}

// summaryIDsOf 返回列表里的模型 ID（失败信息用）。
func summaryIDsOf(items []domain.ModelSummary) []domain.ModelID {
	out := make([]domain.ModelID, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// projectedRow 是**跨实例可比**的行投影：去掉每个库各自生成的随机 ID 与墙钟时间。
type projectedRow struct {
	DisplayName  string
	GroupKey     string
	GroupTitle   string
	VersionLabel string
	VersionSort  int64
	VersionCount int
	State        domain.ModelState
	Notes        string
}

// projectRows 按返回顺序把列表压成可跨实例比较的投影。
//
// 顺序**不排序**：列表顺序本身是语义（updated_at DESC, id ASC），排序后再比会丢掉
// "代表版本排第几"这块证据。
func projectRows(items []domain.ModelSummary) []projectedRow {
	out := make([]projectedRow, 0, len(items))
	for _, it := range items {
		out = append(out, projectedRow{
			DisplayName:  it.DisplayName,
			GroupKey:     normalizeGroupKey(it.GroupKey),
			GroupTitle:   it.GroupTitle,
			VersionLabel: it.VersionLabel,
			VersionSort:  it.VersionSort,
			VersionCount: it.VersionCount,
			State:        it.State,
			Notes:        it.Notes,
		})
	}
	return out
}

// normalizeGroupKey 把未分组模型的合成组键（`model:<id>`）归一成常量。
//
// 为什么必须归一：未分组时组键里**嵌着模型 ID**（ADR 0003 §3 的约定），而模型 ID 是每个库
// 各自生成的随机 ULID——跨实例比较前不归一，这一列永远不相等，"对照"就成了噪声。
// 有组的模型组键是归一后的标题，天然可比（它正是"两个版本被收敛成一组"的证据）。
func normalizeGroupKey(key string) string {
	const prefix = "model:"
	if strings.HasPrefix(key, prefix) {
		return "model:<self>"
	}
	return key
}
