package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/modelversion"
)

// 本文件是历史数据回填（`ysmcloset backfill-groups`）的行为测试（设计稿 §3.3、§9）。
//
// 回填面对的是引入版本组之前入库的模型：它们的 group_id 还是 NULL。
// 断言的四件事（brief Step 1）：回填后同组、版本号正确、group_locked=1 不被改动、
// 重复回填不产生新组。

// seedModel 造"回填前"的历史数据：来源已经有了，模型也建了，但没有组归属。
func (f *fixture) seedModel(sourceID domain.SourceID) domain.ModelID {
	f.t.Helper()
	modelID := domain.ModelID("mdl-" + domain.ModelID(sourceID))
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().Create(ctx, domain.Model{
			ID: modelID, SourceID: sourceID, DisplayName: string(sourceID),
			SearchKey: normalizeKey(string(sourceID)), State: domain.ModelPendingReview,
			RowVersion: 1, CreatedAt: testNow, UpdatedAt: testNow,
		})
		return err
	})
	return modelID
}

// backfill 跑一次回填（默认批量 500）。
func (f *fixture) backfill(opt BackfillOptions) BackfillResult {
	f.t.Helper()
	res, err := f.ing.BackfillGroups(context.Background(), opt)
	if err != nil {
		f.t.Fatalf("BackfillGroups(%+v): %v", opt, err)
	}
	return res
}

// 三个历史模型（group_id IS NULL）回填后应落进同一个组，版本号与排序键正确。
func TestBackfillGroupsAssignsHistoricalModels(t *testing.T) {
	f := newFixture(t)
	names := []string{"Nendoroid 1.0", "Nendoroid 1.9", "Nendoroid 1.10"}
	models := make(map[string]domain.ModelID, len(names))
	for _, name := range names {
		models[name] = f.seedModel(f.addSource(name, ""))
	}
	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("前置条件：回填前不应有组，实际 %v（组不应被 scan 或建模型顺手建出来）", keysOf(groups))
	}

	res := f.backfill(BackfillOptions{Batch: 2})
	if res.Scanned != 3 || res.Assigned != 3 || res.Detached != 0 || res.Failed != 0 {
		t.Fatalf("回填统计=%+v want scanned=3 assigned=3 detached=0 failed=0", res)
	}
	if res.Groups != 1 {
		t.Fatalf("涉及的组数=%d want 1", res.Groups)
	}

	groups := f.groups()
	if len(groups) != 1 {
		t.Fatalf("回填后组数=%d want 1（实际组键：%v）", len(groups), keysOf(groups))
	}
	group, ok := groups[modelversion.NormalizeTitle("Nendoroid")]
	if !ok {
		t.Fatalf("组键应为 %q，实际：%v", modelversion.NormalizeTitle("Nendoroid"), keysOf(groups))
	}
	members := f.members(group.ID)
	if len(members) != 3 {
		t.Fatalf("组内成员=%d want 3", len(members))
	}
	for name, id := range models {
		want := name[len("Nendoroid "):]
		if got := members[id].VersionLabel; got != want {
			t.Fatalf("%s 版本号=%q want %q", name, got, want)
		}
	}
	if members[models["Nendoroid 1.10"]].VersionSort <= members[models["Nendoroid 1.9"]].VersionSort {
		t.Fatalf("1.10 的排序键未大于 1.9：%d <= %d",
			members[models["Nendoroid 1.10"]].VersionSort, members[models["Nendoroid 1.9"]].VersionSort)
	}
}

// 回填必须可重复执行：第二次不产生新组、成员数不变（幂等）。
func TestBackfillGroupsIsIdempotent(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"Nendoroid 1.0", "Nendoroid 2.0"} {
		f.seedModel(f.addSource(name, ""))
	}
	first := f.backfill(BackfillOptions{})
	if first.Groups != 1 {
		t.Fatalf("首次回填组数=%d want 1", first.Groups)
	}
	groupsBefore := f.groups()
	groupBefore, ok := groupsBefore[modelversion.NormalizeTitle("Nendoroid")]
	if !ok {
		t.Fatalf("首次回填未建组，实际：%v", keysOf(groupsBefore))
	}
	membersBefore := len(f.members(groupBefore.ID))

	second := f.backfill(BackfillOptions{})
	groupsAfter := f.groups()
	if len(groupsAfter) != len(groupsBefore) {
		t.Fatalf("重复回填产生了新组：%v → %v", keysOf(groupsBefore), keysOf(groupsAfter))
	}
	if got := len(f.members(groupsAfter[modelversion.NormalizeTitle("Nendoroid")].ID)); got != membersBefore {
		t.Fatalf("重复回填改变了成员数：%d → %d", membersBefore, got)
	}
	if second.Failed != 0 {
		t.Fatalf("重复回填出现失败：%+v", second)
	}
}

// group_locked=1 是人工决定：回填只更新版本号，不改归属（设计稿 §9）。
func TestBackfillGroupsRespectsGroupLocked(t *testing.T) {
	f := newFixture(t)
	lockedModel := f.seedModel(f.addSource("Nendoroid 1.0", ""))

	// 人工把这个模型并入一个手建组，并置 group_locked。
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		g, err := tx.Groups().Ensure(ctx, "人工组", "人工组", testNow)
		if err != nil {
			return err
		}
		return tx.Groups().AssignMembers(ctx, g.ID, []domain.ModelID{lockedModel}, true, testNow)
	})

	res := f.backfill(BackfillOptions{})
	if res.Failed != 0 {
		t.Fatalf("回填失败：%+v", res)
	}

	groups := f.groups()
	manual, ok := groups["人工组"]
	if !ok {
		t.Fatalf("人工组消失，实际：%v", keysOf(groups))
	}
	members := f.members(manual.ID)
	if _, ok := members[lockedModel]; !ok {
		t.Fatalf("锁定模型被移出了人工组，实际成员=%v（组键：%v）", members, keysOf(groups))
	}
	// 版本号仍按文件名更新（归属是人工的，版本号是派生的）。
	if got := members[lockedModel].VersionLabel; got != "1.0" {
		t.Fatalf("锁定模型的版本号=%q want 1.0", got)
	}
	// 自动组的组行可能被 Ensure 建出来（AssignGroup 先 Ensure 再 UPDATE，
	// 端口签名决定的既有行为），但锁定模型**不得**成为它的成员。
	if auto, ok := groups[modelversion.NormalizeTitle("Nendoroid")]; ok {
		if rows := f.members(auto.ID); len(rows) != 0 {
			t.Fatalf("锁定模型被并入自动组，自动组成员=%v", rows)
		}
	}
}

// 预演不得写库：只看统计，不动数据。
func TestBackfillGroupsDryRunWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.seedModel(f.addSource("Nendoroid 1.0", ""))
	f.seedModel(f.addSource("Nendoroid 2.0", ""))

	res := f.backfill(BackfillOptions{DryRun: true})
	if res.Assigned != 2 || res.Groups != 1 {
		t.Fatalf("预演统计=%+v want assigned=2 groups=1", res)
	}
	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("预演建了组：%v", keysOf(groups))
	}
}

// 没有模型的来源（已登记未 ingest）计入 Skipped，不算处理条数。
func TestBackfillGroupsSkipsSourcesWithoutModels(t *testing.T) {
	f := newFixture(t)
	f.addSource("Nendoroid 1.0", "") // 只登记来源，不建模型
	f.seedModel(f.addSource("Nendoroid 2.0", ""))

	res := f.backfill(BackfillOptions{})
	if res.Skipped != 1 {
		t.Fatalf("跳过数=%d want 1", res.Skipped)
	}
	if res.Scanned != 1 || res.Assigned != 1 {
		t.Fatalf("统计=%+v want scanned=1 assigned=1", res)
	}
}

// --limit 限制处理条数：整表扫描要能分次跑（大库上一次跑完会长时间占锁）。
func TestBackfillGroupsHonoursLimit(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"A_1.0", "B_1.0", "C_1.0"} {
		f.seedModel(f.addSource(name, ""))
	}
	res := f.backfill(BackfillOptions{Batch: 1, Limit: 2})
	if res.Scanned != 2 {
		t.Fatalf("处理条数=%d want 2（--limit）", res.Scanned)
	}
	if groups := f.groups(); len(groups) != 2 {
		t.Fatalf("两次处理应建两个组，实际：%v", keysOf(groups))
	}
}

// 无版本号的历史模型回填后仍是"未分组"，不得因此被并成一个大组。
func TestBackfillGroupsLeavesVersionlessModelsUngrouped(t *testing.T) {
	f := newFixture(t)
	f.seedModel(f.addSource("Solo One", ""))
	f.seedModel(f.addSource("Solo Two", ""))

	res := f.backfill(BackfillOptions{})
	if res.Assigned != 0 || res.Detached != 2 {
		t.Fatalf("统计=%+v want assigned=0 detached=2", res)
	}
	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("无版本模型不应建组，实际：%v", keysOf(groups))
	}
}

// 单个模型分组失败不应中断整次回填（分组是派生动作，裁决 5）。
func TestBackfillGroupsContinuesAfterFailure(t *testing.T) {
	f := newFixture(t)
	f.seedModel(f.addSource("Nendoroid 1.0", ""))
	f.seedModel(f.addSource("Nendoroid 2.0", ""))
	f.ing.Store = &failingGroupStore{Store: f.store}
	var logs bytes.Buffer
	f.ing.Log = slog.New(slog.NewTextHandler(&logs, nil))

	res := f.backfill(BackfillOptions{})
	if res.Failed != 2 || res.Assigned != 0 {
		t.Fatalf("统计=%+v want failed=2 assigned=0", res)
	}
	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("注入失败后不该建组，实际：%v", keysOf(groups))
	}
	// 回填"继续跑"不等于"静默跳过"：每条失败都要留一条 warning（裁决 5）。
	if got := strings.Count(logs.String(), "backfill: assign group failed"); got != 2 {
		t.Fatalf("warning 条数=%d want 2，实际日志：%q", got, logs.String())
	}
}

// errInjectedRetry 是"让外层 WithTx 重跑整段回调"的注入信号。
//
// 措辞刻意**不**长得像真的 1213（没有 "Error 1213"/"Deadlock found"）：mariadb 适配器
// 自己的 retryTx 会按错误串识别死锁，若这里伪装成真死锁，真实适配器与用例假件就会
// 叠成两层重试（实测把同一批数了 4 遍，Scanned=8）。注入只服务于假件的那一层。
var errInjectedRetry = errors.New("injected: simulate whole-transaction rerun")

// deadlockOnceStore 模拟 MariaDB 版 WithTx 的事务级重试（42d3e12）：首次**写入型**
// 事务在回调成功后返回 errInjectedRetry，内层事务因此整体回滚（与 InnoDB 的 1213
// 死锁回滚同形），然后整段重跑回调一次。只读事务不重试——真实的死锁只会发生在写路径上。
//
// 为什么在用例里模拟而不是制造真死锁：真死锁要两条连接互等，在 CI 里不稳定；
// 而本用例要钉的是"回调被重跑时统计会不会翻倍"，与死锁怎么产生无关。
type deadlockOnceStore struct {
	app.Store
	writeCalls int // 写入型回调被调用的次数（含重跑）
}

func (s *deadlockOnceStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	for attempt := 1; ; attempt++ {
		wrote := false
		err := s.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
			if fnErr := fn(ctx, writeFlagTx{Tx: tx, wrote: &wrote}); fnErr != nil {
				return fnErr
			}
			if attempt == 1 && wrote {
				return errInjectedRetry // 死锁：本次事务整体回滚
			}
			return nil
		})
		if wrote {
			s.writeCalls++
		}
		if errors.Is(err, errInjectedRetry) {
			continue // 重试只发生在最外层：整段重跑回调
		}
		return err
	}
}

// writeFlagTx 记录"本次事务执行过写入"，供 deadlockOnceStore 决定是否注入 1213。
type writeFlagTx struct {
	app.Tx
	wrote *bool
}

func (t writeFlagTx) Models() app.ModelRepo {
	return writeFlagModels{ModelRepo: t.Tx.Models(), wrote: t.wrote}
}

type writeFlagModels struct {
	app.ModelRepo
	wrote *bool
}

func (m writeFlagModels) AssignGroup(ctx context.Context, modelID domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error {
	*m.wrote = true
	return m.ModelRepo.AssignGroup(ctx, modelID, groupKey, title, versionLabel, versionSort, now)
}

// TestBackfillStatsNotDoubledByTransactionRetry 钉住"重跑不翻倍"。
//
// 回调第一次真的跑完（2 个模型都写了归属）后注入 1213，WithTx 整段重跑；
// 统计若直接累加调用方持有的 res，重跑就会把同一批再数一遍——库里 2 个模型，
// 运维看到"处理 4 条、写入归属 4"，后面的容量判断全跟着错。
func TestBackfillStatsNotDoubledByTransactionRetry(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"Nendoroid 1.0", "Nendoroid 1.9"} {
		f.seedModel(f.addSource(name, ""))
	}
	store := &deadlockOnceStore{Store: f.store}
	f.ing.Store = store

	res := f.backfill(BackfillOptions{})

	if store.writeCalls != 2 {
		t.Fatalf("写入型回调被调用 %d 次，want 2（用例没触发重跑，下面的断言就没有意义）", store.writeCalls)
	}
	if res.Scanned != 2 || res.Assigned != 2 || res.Detached != 0 || res.Skipped != 0 || res.Failed != 0 {
		t.Fatalf("回填统计=%+v want scanned=2 assigned=2 detached=0 skipped=0 failed=0（重跑不得翻倍）", res)
	}
	if res.Groups != 1 {
		t.Fatalf("涉及的组数=%d want 1（重跑不应把同一组记两遍）", res.Groups)
	}
	// 统计与库里的事实必须一致：两次尝试只留下一份归属。
	if groups := f.groups(); len(groups) != 1 {
		t.Fatalf("回填后组数=%d want 1，实际：%v", len(groups), keysOf(groups))
	}
}

// TestBackfillGroupsLimitWithLargeBatchKeepsStats 钉住"达到 --limit 提前结束也要交付统计"。
//
// Batch > Limit（含默认 Batch=500 配小 Limit）时，页内在第 Limit 条之后 break 结束；
// 如果这里写成早退（return nil）跳过循环后的 `stats = s`，会同时坏两件事：
//   - res.Scanned/Assigned/Detached/Skipped/Failed 全是 0，而 Groups 由组键集合算出、有值，
//     报告自相矛盾（运维会以为"什么都没处理，却建了组"）；
//   - 外层 `res.Scanned >= opt.Limit` 永不成立 → --limit 不再限制总量，整库都会被跑完。
func TestBackfillGroupsLimitWithLargeBatchKeepsStats(t *testing.T) {
	f := newFixture(t)
	// 顺序按来源 ID（src-<name>）升序，所以前两个必然是 Alpha/Beta → 两个不同组键。
	for _, name := range []string{"Alpha_1.0", "Beta_1.0", "Gamma_1.0", "Delta_1.0", "Epsilon_1.0"} {
		f.seedModel(f.addSource(name, ""))
	}

	res := f.backfill(BackfillOptions{Batch: 10, Limit: 2})

	if res.Scanned != 2 || res.Assigned != 2 || res.Detached != 0 || res.Skipped != 0 || res.Failed != 0 {
		t.Fatalf("统计=%+v want scanned=2 assigned=2（Batch>Limit 时提前结束也不得把统计归零）", res)
	}
	if res.Groups != 2 {
		t.Fatalf("涉及的组数=%d want 2", res.Groups)
	}
	if got := len(f.groups()); got != 2 {
		t.Fatalf("库里组数=%d want 2（Limit 之后的来源不得被处理），实际：%v", got, keysOf(f.groups()))
	}
}

// TestBackfillGroupsLimitStopsAfterOneBatch 钉住 --limit 的**总量**语义：
// Batch=2、Limit=1 时只处理 1 个来源就整体停止，不是"每页 1 个、把全库跑一遍"。
func TestBackfillGroupsLimitStopsAfterOneBatch(t *testing.T) {
	f := newFixture(t)
	var firstModel domain.ModelID
	for i, name := range []string{"Alpha_1.0", "Beta_1.0", "Gamma_1.0", "Delta_1.0", "Epsilon_1.0", "Zeta_1.0"} {
		id := f.seedModel(f.addSource(name, ""))
		if i == 0 {
			firstModel = id
		}
	}

	res := f.backfill(BackfillOptions{Batch: 2, Limit: 1})

	if res.Scanned != 1 {
		t.Fatalf("处理条数=%d want 1（--limit 是整次运行的上限，不是每页上限）", res.Scanned)
	}
	if res.Groups != 1 {
		t.Fatalf("涉及的组数=%d want 1", res.Groups)
	}
	// model_groups 行数：Groups().List 会过滤 0 成员组（3c281e5），而本路径的组与成员的
	// 写入在同一个事务里、组必然有成员，所以这里的条数等于表的行数。
	groups := f.groups()
	if len(groups) != 1 {
		t.Fatalf("库里组数=%d want 1（多出来的组只能是「每页再处理一条」造成的），实际：%v", len(groups), keysOf(groups))
	}
	for _, g := range groups {
		members := f.members(g.ID)
		if len(members) != 1 {
			t.Fatalf("组 %s 成员数=%d want 1", g.GroupKey, len(members))
		}
		if _, ok := members[firstModel]; !ok {
			t.Fatalf("组 %s 的成员不是首个来源的模型（实际 %v，want %s）", g.GroupKey, members, firstModel)
		}
	}
}
