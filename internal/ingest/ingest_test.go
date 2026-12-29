package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/formats"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// 本文件是 ingest 自动分组与备注预填的行为测试（ADR 0003 §3/§5、设计稿 §7/§9）。
//
// 跑在 MariaDB 上而不是 SQLite：`group_locked`/空组键的语义在两个适配器上
// 有细微差别（T3 fix round 3），生产后端是 MariaDB（ADR 0001），
// 这里断言的是生产上真实发生的组合。跨后端的等价性由 T3/T4 与 tests/parity 覆盖。

var testNow = time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC)

// fixture 是一套真实后端的 Ingester 与它的根目录。
type fixture struct {
	t        *testing.T
	store    app.Store
	ing      *Ingester
	rootID   domain.RootID
	rootPath string
}

// newFixture 建库、建根目录，并返回可直接处理作业的 Ingester。
//
// 解码门控固定为"关闭"：本文件测的是分组/备注，探测路径（probe）就够；
// 让结果取决于本机有没有沙箱会把测试变成"看运气"。
func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := testdb.Create(t)
	db, err := mariadb.Open(dsn)
	if err != nil {
		t.Fatalf("mariadb.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	f := &fixture{
		t:        t,
		store:    db,
		rootPath: t.TempDir(),
		rootID:   "root-1",
		ing: &Ingester{
			Store: db,
			Clock: app.SystemClock{},
			IDs:   app.RandomIDGen{},
			Registry: formats.NewRegistry(
				formats.WithDecodeAllowed(func() (bool, string) { return false, "test" }),
			),
		},
	}
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		return tx.Roots().Create(ctx, domain.Root{
			ID: f.rootID, Path: f.rootPath, Label: "test", Enabled: true,
			DownloadEnabled: true, CreatedAt: testNow,
		})
	})
	return f
}

// inTx 在真实事务里执行 fn，失败即结束测试。
func (f *fixture) inTx(fn func(ctx context.Context, tx app.Tx) error) {
	f.t.Helper()
	if err := f.store.WithTx(context.Background(), fn); err != nil {
		f.t.Fatalf("tx: %v", err)
	}
}

// addSource 在根目录下写一个模型目录并登记来源。
//
// manifest 为空时写"什么都不声明"的清单：探测要靠清单或几何判定包根，
// 真实导出包几乎总有一个，所以样本里也不留空目录。
func (f *fixture) addSource(name, manifest string) domain.SourceID {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.rootPath, name), 0o750); err != nil {
		f.t.Fatalf("mkdir source: %v", err)
	}
	if manifest == "" {
		manifest = `{"model":"main"}`
	}
	must := func(base, body string) {
		if err := os.WriteFile(filepath.Join(f.rootPath, name, base), []byte(body), 0o600); err != nil {
			f.t.Fatalf("write %s: %v", base, err)
		}
	}
	must("manifest.json", manifest)
	must("geometry.json", `{"format_version":"1.12.0","minecraft:geometry":[{"description":{"identifier":"geometry.m"}}]}`)

	src := domain.Source{
		ID:         domain.SourceID("src-" + name),
		RootID:     f.rootID,
		RelPath:    name,
		FileKind:   domain.FileDir,
		Status:     domain.SourceActive,
		Generation: 1, ScanGeneration: 1,
		ContentDigest: "digest-" + name,
		CreatedAt:     testNow, UpdatedAt: testNow,
	}
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Sources().Upsert(ctx, src)
		return err
	})
	return src.ID
}

// ingest 处理一个 ingest_source 作业（与作业循环走同一条入口）。
func (f *fixture) ingest(sourceID domain.SourceID) {
	f.t.Helper()
	job := &domain.Job{ID: "job-" + domain.JobID(sourceID), Kind: domain.JobIngestSource, Payload: string(sourceID)}
	if err := f.ing.Handle(context.Background(), job); err != nil {
		f.t.Fatalf("ingest %s: %v", sourceID, err)
	}
}

// renameSource 改来源的相对路径（模拟文件改名后重新登记）。
func (f *fixture) renameSource(id domain.SourceID, newRelPath string) {
	f.t.Helper()
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		return tx.Sources().Rename(ctx, id, newRelPath, testNow)
	})
}

// modelOf 返回来源对应的模型。
func (f *fixture) modelOf(sourceID domain.SourceID) *domain.Model {
	f.t.Helper()
	var m *domain.Model
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		got, err := tx.Models().BySource(ctx, sourceID)
		if err != nil {
			return err
		}
		m = got
		return nil
	})
	return m
}

// groups 返回全部组（按组键索引）。
func (f *fixture) groups() map[string]*domain.ModelGroup {
	f.t.Helper()
	out := map[string]*domain.ModelGroup{}
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		all, err := tx.Groups().List(ctx)
		if err != nil {
			return err
		}
		for i := range all {
			out[all[i].GroupKey] = &all[i]
		}
		return nil
	})
	return out
}

// members 返回某组的成员摘要（版本号 + 备注按 model ID 索引）。
func (f *fixture) members(groupID domain.ModelGroupID) map[domain.ModelID]domain.ModelSummary {
	f.t.Helper()
	out := map[domain.ModelID]domain.ModelSummary{}
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		rows, err := tx.Groups().Members(ctx, groupID)
		if err != nil {
			return err
		}
		for _, row := range rows {
			out[row.ID] = row
		}
		return nil
	})
	return out
}

// publish 把模型置为已发布。
//
// 不是为了模拟审核流程，而是因为 Detail/Versions 都带可见性谓词
// （state=published 且来源 active）：ingest 结束后模型停在 pending_review，
// 不发布就读不到组字段与备注。断言点仍然是 ingest 写入的值。
func (f *fixture) publish(modelID domain.ModelID) {
	f.t.Helper()
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		revs, err := tx.Revisions().ListByModel(ctx, modelID)
		if err != nil {
			return err
		}
		if len(revs) == 0 {
			return errors.New("模型没有候选版本，无法发布")
		}
		revID := revs[0].ID
		return tx.Models().SetState(ctx, modelID, domain.ModelPublished, &revID, nil, testNow)
	})
}

// detailOfSource 找到来源对应的模型、置为已发布后读详情。
func (f *fixture) detailOfSource(sourceID domain.SourceID) *domain.ModelDetail {
	f.t.Helper()
	return f.detailAfterPublish(f.modelOf(sourceID).ID)
}

// detailAfterPublish 发布模型后读详情（详情带可见性谓词，未发布读不到）。
func (f *fixture) detailAfterPublish(modelID domain.ModelID) *domain.ModelDetail {
	f.t.Helper()
	f.publish(modelID)
	return f.detail(modelID)
}

// detail 返回模型详情（含组字段与备注）。调用前需先 publish。
func (f *fixture) detail(modelID domain.ModelID) *domain.ModelDetail {
	f.t.Helper()
	var d *domain.ModelDetail
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		got, err := tx.Models().Detail(ctx, f.adminVis(ctx, tx), modelID)
		if err != nil {
			return err
		}
		d = got
		return nil
	})
	return d
}

// adminVis 取一个能看到一切的可见性过滤（管理员 + 全部 ACL 组）。
func (f *fixture) adminVis(ctx context.Context, tx app.Tx) domain.VisibilityFilter {
	f.t.Helper()
	groups, err := tx.Identities().ListGroups(ctx, 100)
	if err != nil {
		f.t.Fatalf("list groups: %v", err)
	}
	ids := make([]domain.GroupID, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, g.ID)
	}
	return domain.VisibilityFilter{Role: domain.RoleAdmin, GroupIDs: ids}
}

// 三个带版本号的来源必须落进同一个组，版本号与排序键按数值解释（1.10 > 1.9）。
//
// 这是"自动分组"的核心承诺：同一个模型导出成 1.0/1.9/1.10 三个包时，
// 列表里应当只剩一条，而不是三条互不相干的记录。
func TestIngestAssignsVersionsToSameGroup(t *testing.T) {
	f := newFixture(t)
	names := []string{"初音_未来_1.0", "初音_未来_1.9", "初音_未来_1.10"}
	ids := make([]domain.SourceID, 0, len(names))
	for _, name := range names {
		ids = append(ids, f.addSource(name, ""))
	}
	for _, id := range ids {
		f.ingest(id)
	}

	groups := f.groups()
	if len(groups) != 1 {
		t.Fatalf("组数=%d want 1（组键：%v）", len(groups), keysOf(groups))
	}
	group, ok := groups["初音_未来"]
	if !ok {
		t.Fatalf("组键不存在，实际：%v", keysOf(groups))
	}
	if group.Title != "初音_未来" {
		t.Fatalf("组标题=%q want 初音_未来", group.Title)
	}
	if group.MemberCount != 3 {
		t.Fatalf("组内成员数=%d want 3", group.MemberCount)
	}

	members := f.members(group.ID)
	wantLabels := map[domain.SourceID]string{
		ids[0]: "1.0", ids[1]: "1.9", ids[2]: "1.10",
	}
	for i, id := range ids {
		m := f.modelOf(id)
		row, ok := members[m.ID]
		if !ok {
			t.Fatalf("模型 %s（%s）不在组内，成员：%v", m.ID, names[i], members)
		}
		if row.VersionLabel != wantLabels[id] {
			t.Fatalf("%s 版本号=%q want %q", names[i], row.VersionLabel, wantLabels[id])
		}
	}
	// 1.10 必须排在 1.9 之前：这是"数值排序键"的存在理由。
	if members[f.modelOf(ids[2]).ID].VersionSort <= members[f.modelOf(ids[1]).ID].VersionSort {
		t.Fatalf("1.10 的排序键 %d 未大于 1.9 的 %d",
			members[f.modelOf(ids[2]).ID].VersionSort, members[f.modelOf(ids[1]).ID].VersionSort)
	}
}

// 没有版本词元的来源不得建组：它们各自是一条独立记录（组键只对"同一模型"成立）。
//
// 若把"无版本名"当组键，每个模型都会变成 size=1 的组——列表条数不会错，
// 但版本下拉里会出现一个"没有版本号"的假版本，管理端也无从区分。
func TestIngestVersionlessSourceStaysUngrouped(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("SoloModel", "")
	f.ingest(id)

	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("无版本来源不应建组，实际组：%v", keysOf(groups))
	}
	d := f.detailOfSource(id)
	if d.Group != nil {
		t.Fatalf("无版本来源的 group 应为 nil，实际 %+v", d.Group)
	}
	if d.VersionLabel != "" {
		t.Fatalf("无版本来源的版本号应为空，实际 %q", d.VersionLabel)
	}
}

// 改名后版本词元消失：归属必须跟着解除，否则列表会继续显示已经不存在的版本徽标。
//
// 这条路径走的是"空组键 = 解除归属"，是裁决 1 明确要求的语义。
func TestIngestDetachesGroupWhenVersionTokenDisappears(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("初音_未来_2.0", "")
	f.ingest(id)
	if groups := f.groups(); len(groups) != 1 {
		t.Fatalf("前置条件：应当已建组，实际 %v", keysOf(groups))
	}

	f.renameSource(id, "初音_未来")
	// 目录名也改掉，避免探测依赖旧路径（来源相对路径才是名字的唯一来源）。
	if err := os.Rename(filepath.Join(f.rootPath, "初音_未来_2.0"), filepath.Join(f.rootPath, "初音_未来")); err != nil {
		t.Fatalf("rename dir: %v", err)
	}
	f.ingest(id)

	d := f.detailOfSource(id)
	if d.Group != nil {
		t.Fatalf("改名后归属应被解除，实际 %+v", d.Group)
	}
	if d.VersionLabel != "" {
		t.Fatalf("改名后版本号应清空，实际 %q", d.VersionLabel)
	}
	// 组行本身可以留着（自动分组不清理空组），但成员数必须归零。
	for key, g := range f.groups() {
		if g.MemberCount != 0 {
			t.Fatalf("组 %q 仍有 %d 个成员，解除归属失败", key, g.MemberCount)
		}
	}
}

// 备注预填：清单声明了 min_engine_version 时，新模型带上「引擎要求：≥ <值>」。
func TestIngestPrefillsNotesFromManifest(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("模型_1.0", `{"min_engine_version":"1.7.10","format_version":"2.5.0"}`)
	f.ingest(id)

	d := f.detailOfSource(id)
	if want := "引擎要求：≥ 1.7.10"; d.Notes != want {
		t.Fatalf("备注=%q want %q", d.Notes, want)
	}
}

// 清单只给 format_version 时退回它（设计稿 §7 指定的第二个来源）。
func TestIngestPrefillsNotesFromFormatVersion(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("模型_1.0", `{"format_version":"1.2.0"}`)
	f.ingest(id)

	d := f.detailOfSource(id)
	if want := "引擎要求：≥ 1.2.0"; d.Notes != want {
		t.Fatalf("备注=%q want %q", d.Notes, want)
	}
}

// 清单什么都没声明时备注必须留空：编造引擎要求会误导用户去升/降游戏版本。
func TestIngestLeavesNotesEmptyWhenManifestSilent(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("模型_1.0", `{"model":"main"}`)
	f.ingest(id)

	if d := f.detailOfSource(id); d.Notes != "" {
		t.Fatalf("备注=%q want empty（清单没有声明引擎要求）", d.Notes)
	}
}

// 人工编辑过的备注不能被重扫覆盖（用户填的内容优先于派生信息）。
func TestIngestKeepsUserEditedNotes(t *testing.T) {
	f := newFixture(t)
	id := f.addSource("模型_1.0", `{"min_engine_version":"1.7.10"}`)
	f.ingest(id)
	modelID := f.modelOf(id).ID

	edited := "作者要求：只在我的整合包里用"
	f.inTx(func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, modelID)
		if err != nil {
			return err
		}
		_, err = tx.Models().PatchMetadata(ctx, modelID, m.RowVersion, domain.MetadataPatch{Notes: &edited}, testNow)
		return err
	})

	f.ingest(id)
	if d := f.detailAfterPublish(modelID); d.Notes != edited {
		t.Fatalf("备注=%q want %q（人工编辑不得被预填覆盖）", d.Notes, edited)
	}
}

// 分组失败不得让整次 ingest 失败：分组是派生信息（裁决 5）。
//
// 用一个坏掉的 ModelRepo 包装真实仓储来制造失败——不能靠"数据库挂了"，
// 那会让整笔事务失败，测不到"只跳过分组"这条分支。
func TestIngestGroupFailureDoesNotFailIngest(t *testing.T) {
	f := newFixture(t)
	f.ing.Store = &failingGroupStore{Store: f.store}
	var logs bytes.Buffer
	f.ing.Log = slog.New(slog.NewTextHandler(&logs, nil))
	id := f.addSource("模型_1.0", `{"min_engine_version":"1.7.10"}`)
	f.ingest(id) // 不得 t.Fatal

	d := f.detailOfSource(id)
	if d.Notes != "引擎要求：≥ 1.7.10" {
		t.Fatalf("备注预填应当照常生效，实际 %q", d.Notes)
	}
	if groups := f.groups(); len(groups) != 0 {
		t.Fatalf("分组应当失败了，实际组：%v", keysOf(groups))
	}
	// 裁决 5：失败可以放过，但必须"能被日志发现"。只断言"不报错"会让
	// 有人删掉那行 warn 之后测试照样绿——失败就彻底隐身了。
	if !strings.Contains(logs.String(), "ingest: assign group failed") {
		t.Fatalf("分组失败没有留下 warning 日志，实际日志：%q", logs.String())
	}
	if !strings.Contains(logs.String(), "assign group: injected failure") {
		t.Fatalf("warning 里没有原始错误，排查不到原因：%q", logs.String())
	}
}

// failingGroupStore 让 AssignGroup 返回错误，其它方法透传。
type failingGroupStore struct{ app.Store }

func (s *failingGroupStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx app.Tx) error) error {
	return s.Store.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return fn(ctx, failingGroupTx{Tx: tx})
	})
}

type failingGroupTx struct{ app.Tx }

func (t failingGroupTx) Models() app.ModelRepo { return failingGroupModels{ModelRepo: t.Tx.Models()} }

type failingGroupModels struct{ app.ModelRepo }

func (m failingGroupModels) AssignGroup(ctx context.Context, id domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error {
	return errors.New("assign group: injected failure")
}

// keysOf 把组键集合摊平成有序切片，失败信息里能直接看出"实际算出了什么组键"。
func keysOf(groups map[string]*domain.ModelGroup) []string {
	out := make([]string, 0, len(groups))
	for k := range groups {
		out = append(out, k)
	}
	return out
}
