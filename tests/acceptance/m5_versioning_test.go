package acceptance

// 版本管理（模型组收敛、版本列表、备注、人工分组、受控下载、备注预填）的端到端验收。
//
// 为什么这一组必须走真 HTTP + 真文件 + 真数据库：
//   - 收敛是**列表查询**的语义（同组只出一条、版本号按数值取最高），只有真适配器
//     的聚合 SQL 与真 ACL 谓词才能证明"列表条数真的变了"；
//   - 版本列表的降序、isCurrent 命中哪一行，是"排序键落库 + 请求入口"的联合效果，
//     假件可以两边都写对却互不相干；
//   - 人工拆分/合并的效果要能被**下一次重扫**观察到（group_locked 是唯一防线），
//     重扫必须真的把 ingest 作业跑起来，这依赖真实的扫描器、作业队列与文件 mtime；
//   - 下载的字节一致、临时 zip 可解开、审计落库，用假件替不掉。
//
// 七条断言逐条对应一个 t.Run（脚本里 `-run 'TestVersioning'` 会连子测试一起跑）。
// 失败信息一律打印实际值（组键、版本号、计数、状态码），否则"收敛错了"和"断言写错了"
// 在 CI 输出里长得一样。

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// ysmModelName 返回单文件版本的显示名。
//
// 文件来源的显示名**带扩展名**（见 m3_ysm_test.go 对 protected.ysm 的断言），
// 与目录来源不同；集中成函数，避免用例各处各写一份字面量后悄悄分叉。
func ysmModelName(label string) string { return "单文件_" + label + ".ysm" }

// ysmSeed 是单文件版本的字节：两个版本的**内容不同**。
//
// 为什么必须不同：单文件下载要证明"交付的是请求的那个版本"，若两个版本字节相同，
// 一个"总是交付组代表"的回归就会照样通过（sha256 一致）。
func ysmSeed(label string) []byte {
	if label == "1.9" {
		return []byte{'Y', 'S', 'M', '3', 0x00, 0xBB, 0x11, 0x22}
	}
	return []byte{'Y', 'S', 'M', '3', 0x00, 0xAA}
}

// versionSet 是「同一模型多个版本」的完整现场：真根目录、真模型、真组。
type versionSet struct {
	e      *env
	admin  *session
	root   string
	rootID domain.RootID
	// byLabel 是目录版本的版本号 → 模型 ID（目录名即版本来源）。
	byLabel map[string]domain.ModelID
	// ysmByLabel 是单文件 `.ysm` 版本的版本号 → 模型 ID（withYSM 时有效）。
	//
	// 与 byLabel 分开：两条子链的版本号相同（都是 1.0/1.9），混在一张表里
	// 后写的那条会覆盖前一条，断言就会在不报错的情况下测错对象。
	ysmByLabel map[string]domain.ModelID
}

// newVersionSet 写出三个版本目录（withYSM 时再加两个单文件版本）、扫描、等 ingest、逐个批准。
//
// 版本号刻意选 1.0 / 1.9 / 1.10：字符串比较会把 1.10 排在 1.9 之前，数值比较则相反，
// 于是"最高版本是哪个"就直接暴露了排序键是不是数值口径（ADR 0003 §1）。
func newVersionSet(t *testing.T, e *env, admin *session, rating domain.TagID, withYSM bool) *versionSet {
	t.Helper()
	root := t.TempDir()
	for _, label := range []string{"1.0", "1.9", "1.10"} {
		writePlainModelDir(t, filepath.Join(root, "模型_"+label))
	}
	ysmLabels := []string{}
	if withYSM {
		// 只需要魔数：本用例只走索引口径，不依赖解码（可信根/沙箱都不参与）。
		// 造两个版本是为了让单文件下载也能区分"交付的是请求的那一条"。
		ysmLabels = []string{"1.0", "1.9"}
		for _, label := range ysmLabels {
			writeYSM(t, filepath.Join(root, ysmModelName(label)), ysmSeed(label)...)
		}
	}
	created := createRootAndScan(t, e, admin, root)

	waitReviews(t, admin, 3+len(ysmLabels))
	e.approvePending(t, admin, rating)

	set := &versionSet{
		e: e, admin: admin, root: root, rootID: created.ID,
		byLabel:    map[string]domain.ModelID{},
		ysmByLabel: map[string]domain.ModelID{},
	}
	ysmNames := map[string]string{} // 显示名 → 版本号
	for _, label := range ysmLabels {
		ysmNames[ysmModelName(label)] = label
	}
	for _, it := range listModels(t, admin, "?grouped=false&limit=50") {
		if label, ok := ysmNames[it.DisplayName]; ok {
			set.ysmByLabel[label] = it.ID
			continue
		}
		set.byLabel[it.VersionLabel] = it.ID
	}
	// 装置自身先自证：否则后面的断言都建立在错数据上，"看起来合理"的结论毫无价值。
	for _, label := range []string{"1.0", "1.9", "1.10"} {
		if set.byLabel[label] == "" {
			t.Fatalf("装置不成立：缺少版本 %q 的模型（现有版本号 %v，显示名 %v）",
				label, labelsOfModels(t, admin), displayNames(listModels(t, admin, "?grouped=false&limit=50")))
		}
	}
	for _, label := range ysmLabels {
		if set.ysmByLabel[label] == "" {
			t.Fatalf("装置不成立：缺少 .ysm 单文件版本 %q（显示名 %q）", label, ysmModelName(label))
		}
	}
	return set
}

// ---- 夹具与查询辅助 ----

// createRootAndScan 用真实 HTTP 建根并跑完一次扫描，返回根。
func createRootAndScan(t *testing.T, e *env, s *session, path string) domain.Root {
	t.Helper()
	var created domain.Root
	s.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": path}).
		mustStatus(t, http.StatusCreated, "建根 "+path).Decode(t, &created)
	rescanRoot(t, e, s, created.ID)
	return created
}

// rescanRoot 触发一次扫描并等扫描作业进入终态。
//
// 扫描作业只负责"发现/登记来源"，ingest 是随后入队的独立作业；
// 需要 ingest 结果的用例还要再调 waitJobsIdle。
func rescanRoot(t *testing.T, e *env, s *session, rootID domain.RootID) {
	t.Helper()
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	s.Do(http.MethodPost, "/api/v1/admin/roots/"+string(rootID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "扫描 "+string(rootID)).Decode(t, &accepted)
	if state := e.waitForJob(s, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("扫描作业 state=%q want succeeded（root=%s）", state, rootID)
	}
}

// waitJobsIdle 等作业队列排空（扫描结束后 ingest 还在跑，不能只看扫描作业）。
//
// 用独立只读连接轮询 jobs 表：作业状态是"这次重扫到底跑完了没有"的唯一真值，
// 靠"等 1 秒"之类的睡眠猜时机，会在慢机器上假绿（重扫还没跑就断言"没并回去"）。
func (e *env) waitJobsIdle(t *testing.T, why string) {
	t.Helper()
	db, err := sql.Open("mysql", e.dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	var last int
	ok := waitUntil(func() bool {
		if err := db.QueryRow("SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running')").Scan(&last); err != nil {
			return false
		}
		return last == 0
	})
	if !ok {
		t.Fatalf("%s：作业队列在超时前没有排空（仍有 %d 个 queued/running）", why, last)
	}
}

// waitReviews 等待待审条目数到达 want（ingest 是异步作业）。
func waitReviews(t *testing.T, s *session, want int) []domain.ReviewItem {
	t.Helper()
	var items []domain.ReviewItem
	ok := waitUntil(func() bool {
		var page []domain.ReviewItem
		if r := s.GetJSON("/api/v1/admin/reviews", &page); r.Status != http.StatusOK {
			return false
		}
		items = page
		return len(page) == want
	})
	if !ok {
		names := make([]string, 0, len(items))
		for _, it := range items {
			names = append(names, it.DisplayName)
		}
		t.Fatalf("待审条目=%d want %d（现有 %v）", len(items), want, names)
	}
	return items
}

// listModels 按给定查询串取列表（默认走收敛路径）。
func listModels(t *testing.T, s *session, query string) []domain.ModelSummary {
	t.Helper()
	var page struct {
		Items []domain.ModelSummary `json:"items"`
	}
	s.GetJSON("/api/v1/models"+query, &page).mustStatus(t, http.StatusOK, "列表 "+query)
	return page.Items
}

// modelVersionsOf 取某个版本的版本列表。
func modelVersionsOf(t *testing.T, s *session, id domain.ModelID) []domain.ModelVersion {
	t.Helper()
	var page struct {
		Items []domain.ModelVersion `json:"items"`
	}
	s.GetJSON("/api/v1/models/"+string(id)+"/versions", &page).
		mustStatus(t, http.StatusOK, "版本列表 "+string(id))
	return page.Items
}

// modelDetailOf 取详情（同时拿到 rowVersion 供 If-Match 使用）。
func modelDetailOf(t *testing.T, s *session, id domain.ModelID) domain.ModelDetail {
	t.Helper()
	var d domain.ModelDetail
	s.GetJSON("/api/v1/models/"+string(id), &d).mustStatus(t, http.StatusOK, "详情 "+string(id))
	return d
}

// listModelGroupsOf 取模型组（管理端全量视图，仅管理员）。
func listModelGroupsOf(t *testing.T, s *session) []domain.ModelGroup {
	t.Helper()
	var groups []domain.ModelGroup
	s.GetJSON("/api/v1/admin/model-groups", &groups).mustStatus(t, http.StatusOK, "模型组列表")
	return groups
}

// modelETag 按契约生成模型强 ETag（`"m-<id>-<rowVersion>"`）。
func modelETag(id domain.ModelID, version int64) string {
	return `"m-` + string(id) + `-` + itoa(version) + `"`
}

// touchFile 只改包内某个文件的 mtime、不改内容。
//
// 为什么这样能触发重扫：包目录的候选身份（kind/size/mtime，见 scanner.walker 里
// 对 `job.rel` 的 Lstat）来自**目录自身**，所以改子文件的 mtime 不会让
// scanner.quickIdentityEqual 变假；真正让来源判定为"变化"的是**包摘要**——
// scanner.digestEntries 把每个条目的 (kind, 规范路径, 大小, mtime 纳秒) 都写进哈希，
// 因此子文件 mtime 一变，目录摘要就变，digestMatches 为假，于是重跑 ingest。
//
// 为什么不用改内容：内容一改，来源代次递进、模型回到待审、交付字节也变——
// 那会让"分组/备注没被覆盖"和"内容本来就变了"混在一起，断言就不再有诊断力。
func touchFile(t *testing.T, path string) {
	t.Helper()
	now := time.Now()
	if err := os.Chtimes(path, now, now.Add(2*time.Second)); err != nil {
		t.Fatalf("touch %s: %v", path, err)
	}
}

// tagModelDirect 直接给模型挂标签。
//
// 为什么绕过 HTTP：受限自定义标签（受控标签）没有对外的写入口——catalog.Patch 会按
// 角色拒绝（见 domain.MetadataPatch 的注释与 acl_test.seedModel 的说明）。
// 本用例要验的是"挂了受限标签之后，收敛与版本列表是否把它挡在外面"，
// 标签怎么挂上去不是被测对象，所以沿用既有验收夹具的直接写库做法。
func (e *env) tagModelDirect(t *testing.T, modelID domain.ModelID, tagID domain.TagID) {
	t.Helper()
	ctx := context.Background()
	var rowVersion int64
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		m, err := tx.Models().Get(ctx, modelID)
		if err != nil {
			return err
		}
		rowVersion = m.RowVersion
		return nil
	}); err != nil {
		t.Fatalf("读 %s 的 row_version: %v", modelID, err)
	}
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		_, err := tx.Models().PatchMetadata(ctx, modelID, rowVersion,
			domain.MetadataPatch{AddTags: []domain.TagID{tagID}}, domain.Time(nowUTC()))
		return err
	}); err != nil {
		t.Fatalf("给 %s 挂标签 %s: %v", modelID, tagID, err)
	}
}

// groupLockedFlag 直查 models.group_locked（0/1）。
//
// 用参数化查询而不是把 ID 拼进 SQL 字符串：值虽然是服务端生成的 ID（无注入面），
// 但拼串写法一旦被复制到别处就会变成真正的注入面，仓库风格也统一用占位符。
func groupLockedFlag(t *testing.T, e *env, id domain.ModelID) int {
	t.Helper()
	db, err := sql.Open("mysql", e.dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM models WHERE id = ? AND group_locked = 1", string(id)).Scan(&n); err != nil {
		t.Fatalf("查询 %s 的 group_locked: %v", id, err)
	}
	return n
}

// firstRunes 返回字符串前 n 个字符（失败信息里给出可辨认的内容片段）。
func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// labelsOfModels 返回列表里所有版本号（失败信息用）。
func labelsOfModels(t *testing.T, s *session) []string {
	t.Helper()
	out := []string{}
	for _, it := range listModels(t, s, "?grouped=false&limit=50") {
		out = append(out, it.VersionLabel)
	}
	return out
}

// versionLabels 把版本列表压成版本号切片（顺序即返回顺序）。
func versionLabels(versions []domain.ModelVersion) []string {
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		out = append(out, v.VersionLabel)
	}
	return out
}

// summaryFingerprint 把列表条目压成一行，用于失败信息（brief：必须打印实际值）。
func summaryFingerprint(it domain.ModelSummary) string {
	return fmt.Sprintf("id=%s name=%q groupKey=%q groupTitle=%q versionLabel=%q versionSort=%d versionCount=%d notes=%q",
		it.ID, it.DisplayName, it.GroupKey, it.GroupTitle, it.VersionLabel, it.VersionSort, it.VersionCount, it.Notes)
}

// ---- 七条断言 ----

// TestVersioning 是「版本管理是否真的做到了」的总证据。
func TestVersioning(t *testing.T) {
	// 1) 收敛：三个版本只出一条，且版本号是数值排序的最高者。
	t.Run("三个版本收敛为一条且版本号按数值取最高", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		set := newVersionSet(t, e, admin, e.seedTag("all-ages", domain.TagRating), false)

		items := listModels(t, admin, "")
		if len(items) != 1 {
			t.Fatalf("收敛后列表应只有 1 条，实际 %d 条：%v", len(items), fingerprints(items))
		}
		got := items[0]
		if got.VersionLabel != "1.10" {
			t.Fatalf("versionLabel=%q want 1.10（实际条目：%s）——1.9/1.10 谁大只有数值排序能给对",
				got.VersionLabel, summaryFingerprint(got))
		}
		if got.VersionCount != 3 {
			t.Fatalf("versionCount=%d want 3（versionLabel=%q groupKey=%q）",
				got.VersionCount, got.VersionLabel, got.GroupKey)
		}
		if got.ID != set.byLabel["1.10"] {
			t.Fatalf("代表版本 id=%s want %s（1.10 那条）；实际条目：%s",
				got.ID, set.byLabel["1.10"], summaryFingerprint(got))
		}
		if got.GroupKey == "" || got.GroupTitle != "模型" {
			t.Fatalf("组键/组标题=%q/%q want 非空/\"模型\"（目录名剥掉版本词元后应是组标题）",
				got.GroupKey, got.GroupTitle)
		}
	})

	// 2) 版本列表：降序 1.10/1.9/1.0，isCurrent 只命中请求的那一条。
	t.Run("版本列表按数值降序且 isCurrent 只命中请求版本", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		set := newVersionSet(t, e, admin, e.seedTag("all-ages", domain.TagRating), false)

		versions := modelVersionsOf(t, admin, set.byLabel["1.10"])
		if len(versions) != 3 {
			t.Fatalf("版本列表=%d 条 want 3（实际版本号 %v）", len(versions), versionLabels(versions))
		}
		want := []string{"1.10", "1.9", "1.0"}
		for i, label := range want {
			if versions[i].VersionLabel != label {
				t.Fatalf("版本列表顺序=%v want %v（字符串排序会给出 1.9,1.10,1.0）",
					versionLabels(versions), want)
			}
		}
		assertCurrentOnly(t, versions, set.byLabel["1.10"])

		// 从中间的版本进来：isCurrent 必须跟着请求走，而不是跟着"最新版本"走。
		fromMid := modelVersionsOf(t, admin, set.byLabel["1.9"])
		assertCurrentOnly(t, fromMid, set.byLabel["1.9"])
		if len(fromMid) != 3 || fromMid[1].VersionLabel != "1.9" {
			t.Fatalf("从 1.9 进入的版本列表=%v（want 3 条且中间是 1.9）", versionLabels(fromMid))
		}
	})

	// 3) ACL：给 1.0 挂「只允许另一组」的受限标签后，收敛、版本列表、逐版本列表都看不到它。
	t.Run("受限标签把 1.0 挡在可见集之外", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		set := newVersionSet(t, e, admin, e.seedTag("all-ages", domain.TagRating), false)

		// 受限标签的允许组刻意不含管理员所在的任何组（管理员没有组）：
		// 组只做展示收敛、永不下放权限，所以管理员同样被挡住（设计稿 §2.1）。
		allowed := e.seedGroup("version-acl-allowed")
		restricted := e.seedTag("version-restricted", domain.TagCustom)
		e.setPolicy(restricted, allowed)
		e.tagModelDirect(t, set.byLabel["1.0"], restricted)

		items := listModels(t, admin, "")
		if len(items) != 1 {
			t.Fatalf("收敛后列表应仍是 1 条，实际 %d 条：%v", len(items), fingerprints(items))
		}
		if got := items[0]; got.VersionCount != 2 || got.VersionLabel != "1.10" {
			t.Fatalf("versionCount=%d versionLabel=%q want 2/\"1.10\"（实际条目：%s）",
				got.VersionCount, got.VersionLabel, summaryFingerprint(got))
		}

		versions := modelVersionsOf(t, admin, set.byLabel["1.10"])
		if len(versions) != 2 {
			t.Fatalf("版本列表=%d 条 want 2（实际版本号 %v）", len(versions), versionLabels(versions))
		}
		for _, v := range versions {
			if v.VersionLabel == "1.0" {
				t.Fatalf("不可见的 1.0 出现在版本列表里：%v（不可见 = 不存在）", versionLabels(versions))
			}
		}

		// grouped=false 只是关掉收敛，不能绕过可见性：1.0 仍然不出现。
		flat := listModels(t, admin, "?grouped=false&limit=50")
		if len(flat) != 2 {
			t.Fatalf("grouped=false 列表=%d 条 want 2（实际版本号 %v）", len(flat), labelsOfModels(t, admin))
		}
		for _, it := range flat {
			if it.VersionLabel == "1.0" {
				t.Fatalf("grouped=false 泄露了不可见的 1.0：%s", summaryFingerprint(it))
			}
		}

		// 详情里的组计数必须是**可见**版本数：组里实际有 3 个版本、其中 1 个被 ACL 挡掉，
		// 若 group.memberCount 仍是全量的 3，读者就能据此确认"还有一个我看不见的版本"
		// （versionCount=2 但 memberCount=3 是自相矛盾且会泄露的）。两个数必须同源。
		detail := modelDetailOf(t, admin, set.byLabel["1.10"])
		if detail.VersionCount != 2 {
			t.Fatalf("详情 versionCount=%d want 2（不可见版本不计数）", detail.VersionCount)
		}
		if detail.Group == nil {
			t.Fatalf("详情缺少 group（want 标题 %q 的组）", "模型")
		}
		if detail.Group.MemberCount != 2 {
			t.Fatalf("详情 group.memberCount=%d want 2（与 versionCount 同源；组内全量成员是 3）",
				detail.Group.MemberCount)
		}
		if len(detail.Versions) != 2 {
			t.Fatalf("详情 versions=%d 条 want 2（实际 %v）", len(detail.Versions), versionLabels(detail.Versions))
		}

		// 直接用 1.0 的 ID 也读不到（少一条侧信道）。两条读路径都封：
		// 详情与版本列表（后者以 Detail 为门，所以"版本列表"这条路会先 404，
		// 而不是返回一条别的组的可见版本）。
		admin.GetJSON("/api/v1/models/"+string(set.byLabel["1.0"]), nil).
			mustStatus(t, http.StatusNotFound, "不可见版本的详情")
		admin.GetJSON("/api/v1/models/"+string(set.byLabel["1.0"])+"/versions", nil).
			mustStatus(t, http.StatusNotFound, "不可见版本的版本列表")
	})

	// 4) 备注：写读一致、1001 字符 422（字段名 notes）、If-Match 不匹配 412。
	t.Run("备注 PATCH 的可见性与校验", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		set := newVersionSet(t, e, admin, e.seedTag("all-ages", domain.TagRating), false)

		target := set.byLabel["1.10"]
		const notes = "引擎要求：≥ 1.20.10（人工补注）"
		detail := modelDetailOf(t, admin, target)
		patchResp := admin.DoH(http.MethodPatch, "/api/v1/models/"+string(target), map[string]any{
			"notes": notes,
		}, map[string]string{"If-Match": modelETag(target, detail.RowVersion)}).
			mustStatus(t, http.StatusOK, "写备注")

		// PATCH 的响应与 GET 详情必须同构：前端保存成功后直接 setDetail(next)，
		// versions 若因 omitempty 为空，版本面板会在"保存成功"的那一刻消失。
		var patched domain.ModelDetail
		patchResp.Decode(t, &patched)
		if len(patched.Versions) == 0 {
			t.Fatalf("PATCH 响应 versions 为空（GET 有 %d 条）——前端保存备注后会丢掉版本面板",
				len(detail.Versions))
		}
		if len(patched.Versions) != len(detail.Versions) {
			t.Fatalf("PATCH 响应 versions=%d 条, GET=%d 条；两处必须同源",
				len(patched.Versions), len(detail.Versions))
		}
		if got, want := versionLabels(patched.Versions), versionLabels(detail.Versions); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("PATCH 响应 versions=%v, GET=%v；内容必须一致", got, want)
		}

		if got := modelDetailOf(t, admin, target).Notes; got != notes {
			t.Fatalf("详情 notes=%q want %q", got, notes)
		}
		items := listModels(t, admin, "")
		if len(items) != 1 {
			t.Fatalf("列表=%d 条 want 1：%v", len(items), fingerprints(items))
		}
		if items[0].Notes != notes {
			t.Fatalf("列表 notes=%q want %q（列表与详情必须同源）", items[0].Notes, notes)
		}

		// 长度边界：1000 合法、1001 拒绝。两侧都断，才能证明 422 是长度判定的结果，
		// 而不是"这个字段一律 422"。
		boundary := strings.Repeat("字", 1000)
		fresh := modelDetailOf(t, admin, target).RowVersion
		admin.DoH(http.MethodPatch, "/api/v1/models/"+string(target), map[string]any{
			"notes": boundary,
		}, map[string]string{"If-Match": modelETag(target, fresh)}).
			mustStatus(t, http.StatusOK, "1000 字符备注")

		fresh = modelDetailOf(t, admin, target).RowVersion
		r := admin.DoH(http.MethodPatch, "/api/v1/models/"+string(target), map[string]any{
			"notes": strings.Repeat("字", 1001),
		}, map[string]string{"If-Match": modelETag(target, fresh)})
		r.mustStatus(t, http.StatusUnprocessableEntity, "1001 字符备注")
		var body struct {
			Code    string              `json:"code"`
			Details []domain.FieldError `json:"details"`
		}
		r.Decode(t, &body)
		if body.Code != "VALIDATION_FAILED" {
			t.Fatalf("1001 字符：code=%q want VALIDATION_FAILED（body=%s）", body.Code, truncate(r.Body))
		}
		if len(body.Details) != 1 || body.Details[0].Field != "notes" {
			t.Fatalf("1001 字符：details=%+v want 单条 field=notes", body.Details)
		}

		// If-Match 不匹配：拒绝而不是静默覆盖（并发编辑的唯一防线）。
		//
		// 断言的是"备注仍是上一步刚写入的 1000 字"而不是"不是这次的内容"：
		// 后者对"备注被清空/被别人改坏"也会通过，诊断力不够。
		admin.DoH(http.MethodPatch, "/api/v1/models/"+string(target), map[string]any{
			"notes": "并发覆盖尝试",
		}, map[string]string{"If-Match": modelETag(target, fresh-1)}).
			mustStatus(t, http.StatusPreconditionFailed, "过期 If-Match")
		if got := modelDetailOf(t, admin, target).Notes; got != boundary {
			t.Fatalf("过期 If-Match 之后 notes 变了：len=%d want 上一步写入的 1000 字（内容前 20 字 %q）",
				len([]rune(got)), firstRunes(got, 20))
		}
	})

	// 5) 人工拆分/合并：列表条数跟着变，且 group_locked 让下一次重扫不敢改回自动归属。
	t.Run("人工拆分与合并后 group_locked 挡住自动分组", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		rating := e.seedTag("all-ages", domain.TagRating)
		set := newVersionSet(t, e, admin, rating, false)

		group := groupByTitle(t, admin, "模型")
		if group.MemberCount != 3 {
			t.Fatalf("模型组 memberCount=%d want 3（groups=%v）", group.MemberCount, groupFingerprints(listModelGroupsOf(t, admin)))
		}

		mid := set.byLabel["1.9"]
		admin.Do(http.MethodPost, "/api/v1/admin/model-groups/"+string(group.ID)+"/split",
			map[string]any{"modelIds": []domain.ModelID{mid}}).
			mustStatus(t, http.StatusNoContent, "拆出 1.9")

		before := listModelGroupsOf(t, admin)
		split := groupByTitle(t, admin, "模型"+splitSuffixForTest)
		if split.ID == group.ID || split.ID == "" {
			t.Fatalf("拆出后应出现新组（现有 %v）", groupFingerprints(before))
		}
		if items := listModels(t, admin, ""); len(items) != 2 {
			t.Fatalf("拆分后列表=%d 条 want 2：%v", len(items), fingerprints(items))
		}

		// 重扫：ingest 会重新计算组归属，但这一行已被人工锁定 —— 它只该更新版本号。
		touchFile(t, filepath.Join(set.root, "模型_1.9"))
		rescanRoot(t, e, admin, set.rootID)
		e.waitJobsIdle(t, "拆分后重扫")

		after := listModelGroupsOf(t, admin)
		if got := groupByTitle(t, admin, "模型").MemberCount; got != 2 {
			t.Fatalf("重扫后模型组 memberCount=%d want 2（groups=%v）——自动分组把拆出的版本又并回去了",
				got, groupFingerprints(after))
		}
		if got := groupByTitle(t, admin, "模型"+splitSuffixForTest).MemberCount; got != 1 {
			t.Fatalf("重扫后拆分组 memberCount=%d want 1（groups=%v）", got, groupFingerprints(after))
		}
		// 标记本身直查一次：它是「重扫不能改归属」的唯一依据，且没有对外读端点。
		if n := groupLockedFlag(t, e, mid); n != 1 {
			t.Fatalf("拆出的版本 group_locked 标记=%d want 1", n)
		}

		// 重扫把来源送回待审，批准后才能再用列表确认条数。
		approveAllPending(t, e, admin, rating)
		if items := listModels(t, admin, ""); len(items) != 2 {
			t.Fatalf("批准后列表=%d 条 want 2（拆分仍然成立）：%v", len(items), fingerprints(items))
		}

		// 并回原组：目标是原组 ID，成员是刚拆出的版本。
		admin.Do(http.MethodPost, "/api/v1/admin/model-groups/"+string(group.ID)+"/members",
			map[string]any{"modelIds": []domain.ModelID{mid}}).
			mustStatus(t, http.StatusNoContent, "把 1.9 并回原组")
		merged := listModels(t, admin, "")
		if len(merged) != 1 || merged[0].VersionCount != 3 {
			t.Fatalf("并回后列表=%d 条 versionCount=%d want 1/3：%v",
				len(merged), firstCount(merged), fingerprints(merged))
		}

		// 再扫一次：人工并回后的归属同样被锁住，仍然只出一条。
		touchFile(t, filepath.Join(set.root, "模型_1.9"))
		rescanRoot(t, e, admin, set.rootID)
		e.waitJobsIdle(t, "并回后重扫")
		approveAllPending(t, e, admin, rating)
		again := listModels(t, admin, "")
		if len(again) != 1 || again[0].VersionCount != 3 {
			t.Fatalf("并回后重扫列表=%d 条 versionCount=%d want 1/3：%v",
				len(again), firstCount(again), fingerprints(again))
		}
		if got := groupByTitle(t, admin, "模型").MemberCount; got != 3 {
			t.Fatalf("并回后模型组 memberCount=%d want 3（groups=%v）", got, groupFingerprints(listModelGroupsOf(t, admin)))
		}
	})

	// 6) 受控下载：默认关闭且不泄露路径；开启后字节一致、zip 可解开、审计落库。
	t.Run("受控下载的开关、字节一致与审计", func(t *testing.T) {
		// 清空宿主环境变量："默认关闭"这条断言只能取决于本用例，不能被外面导出的
		// YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD=1 假绿。
		t.Setenv("YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD", "")
		t.Setenv("YSMCLOSET_PACKAGE_MAX_BYTES", "")
		off := newEnv(t)
		off.seedAdmin(t)
		offAdmin := off.login("admin", "admin-password-123")
		offSet := newVersionSet(t, off, offAdmin, off.seedTag("all-ages", domain.TagRating), true)

		// 关闭态：与 tests/acceptance/m5_download_test.go 的
		// TestPackageDownloadDisabledByDefaultReturns403 有意重复一次。
		// 那一组用 seedPackageModel 直写库造模型，覆盖的是"守卫矩阵逐条"；
		// 这里用**扫描 + 审核出来的真模型**，是端到端链路上"默认关"的落点——
		// 少了它，"版本管理做完了但默认就对外发文件"这种回归在验收里没有观察点。
		r := offAdmin.Do(http.MethodGet, "/api/v1/models/"+string(offSet.byLabel["1.10"])+"/package", nil)
		r.mustStatus(t, http.StatusForbidden, "默认关闭的下载")
		if code := apiErrorCode(t, r); code != "DOWNLOAD_DISABLED" {
			t.Fatalf("关闭时 code=%q want DOWNLOAD_DISABLED（body=%s）", code, truncate(r.Body))
		}
		// 错误体不能变成路径探测器：既不含根路径，也不含源文件名。
		if bytes.Contains(r.Body, []byte(offSet.root)) || bytes.Contains(r.Body, []byte("模型_1.10")) {
			t.Fatalf("403 响应体泄露了源路径（root=%q）：%s", offSet.root, truncate(r.Body))
		}

		// 开启：走组合根（wire.Options → app.Config.AllowPackageDownload）。
		// 与"读环境变量 YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD=1"是同一条接线（wire.go 里两者取或），
		// 这里用显式参数，避免用例之间靠进程环境互相影响。
		on := newDownloadEnv(t, true, 0)
		on.seedAdmin(t)
		onAdmin := on.login("admin", "admin-password-123")
		set := newVersionSet(t, on, onAdmin, on.seedTag("all-ages", domain.TagRating), true)

		// 6a) 目录来源：现场打包成 zip。
		//
		// 刻意请求 **1.9（非代表版本）**，而不是收敛后的代表版本 1.10：
		// 组代表是 1.10（前面的用例已断言），若下载端点"总是交付组代表/最新版本"，
		// 请求 1.10 会照样通过。请求 1.9 并核对附件名 / zip 条目前缀 / 审计版本号，
		// 才真正证明"交付的是请求的那一个版本"。
		const wantLabel = "1.9"
		dirID := set.byLabel[wantLabel]
		dirResp := onAdmin.Do(http.MethodGet, "/api/v1/models/"+string(dirID)+"/package", nil)
		dirResp.mustStatus(t, http.StatusOK, "目录包下载（请求 1.9）")
		dirCD := dirResp.Header.Get("Content-Disposition")
		if !strings.Contains(dirCD, "filename*=UTF-8''") {
			t.Fatalf("Content-Disposition=%q 缺少 RFC 6266 的 filename*（中文名会落成乱码）", dirCD)
		}
		wantZipName := "模型_" + wantLabel + ".zip"
		if got := rfc5987Name(t, dirCD); got != wantZipName {
			t.Fatalf("请求版本 %s 的附件名解出 %q，want %q（交付的不是请求的那个版本）",
				wantLabel, got, wantZipName)
		}
		zr, err := zip.NewReader(bytes.NewReader(dirResp.Body), int64(len(dirResp.Body)))
		if err != nil {
			t.Fatalf("目录包响应不是可解开的 zip：%v（%d 字节）", err, len(dirResp.Body))
		}
		entry := map[string][]byte{}
		prefix := "模型_" + wantLabel + "/"
		for _, f := range zr.File {
			// zip 内条目名是 `<包目录名>/<相对路径>`：前缀即"打包的是哪个版本目录"。
			if !strings.HasPrefix(f.Name, prefix) {
				t.Fatalf("zip 条目 %q 不在前缀 %q 下（请求版本 %s）", f.Name, prefix, wantLabel)
			}
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("打开 zip 条目 %s: %v", f.Name, err)
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("读取 zip 条目 %s: %v", f.Name, err)
			}
			entry[f.Name] = data
		}
		for _, name := range []string{"geometry.json", "animation.json", "texture.png"} {
			want, err := os.ReadFile(filepath.Join(set.root, "模型_"+wantLabel, name))
			if err != nil {
				t.Fatalf("读源文件 %s: %v", name, err)
			}
			key := prefix + name
			if !bytes.Equal(entry[key], want) {
				t.Fatalf("zip 条目 %q 内容=%d 字节，与源文件 %d 字节不一致", key, len(entry[key]), len(want))
			}
		}
		// 临时 zip 必须随响应结束被删除（端到端路径上唯一观察点）。
		on.assertTmpEmpty(t, "目录包下载后")

		// 6b) 单文件来源：交付字节的 sha256 必须与磁盘上的源包一致。
		//
		// 单文件这一路同样请求非代表版本（组里还有 1.9），且两个版本的字节不同，
		// 因此"交付了组代表"会立刻表现为 sha256 不一致。
		const fileLabel = "1.0"
		srcName := ysmModelName(fileLabel)
		srcPath := filepath.Join(set.root, srcName)
		srcBytes, err := os.ReadFile(srcPath)
		if err != nil {
			t.Fatalf("读源包 %s: %v", srcPath, err)
		}
		// 装置自证：同组另一版本的字节必须不同，否则 sha256 断言区分不出交付了哪一条。
		otherBytes, err := os.ReadFile(filepath.Join(set.root, ysmModelName("1.9")))
		if err != nil {
			t.Fatalf("读另一版本源包: %v", err)
		}
		if bytes.Equal(otherBytes, srcBytes) {
			t.Fatal("装置不成立：单文件两个版本字节相同，sha256 无法证明交付的是请求版本")
		}
		fileResp := onAdmin.Do(http.MethodGet, "/api/v1/models/"+string(set.ysmByLabel[fileLabel])+"/package", nil)
		fileResp.mustStatus(t, http.StatusOK, "单文件下载（请求 1.0）")
		wantSum := sha256.Sum256(srcBytes)
		gotSum := sha256.Sum256(fileResp.Body)
		if wantSum != gotSum {
			t.Fatalf("请求版本 %s：sha256(交付)=%x sha256(源包)=%x（交付 %d 字节，源包 %d 字节）",
				fileLabel, gotSum, wantSum, len(fileResp.Body), len(srcBytes))
		}
		cd := fileResp.Header.Get("Content-Disposition")
		// ASCII 兜底会把非 ASCII 换成 '_'，因此文件名只能从 filename* 解回来。
		if got := rfc5987Name(t, cd); got != srcName {
			t.Fatalf("Content-Disposition=%q 的 filename* 解出 %q，want 源包名 %q（中文名只有 filename* 能正确落盘）",
				cd, got, srcName)
		}
		on.assertTmpEmpty(t, "单文件下载后")

		// 6c) 审计：两次取件各一条，detail 里的版本号必须是**请求的那个**（1.9 与 1.0），
		// 不是组代表 1.10 —— 否则"审计记的是本次交付"就无从证明。
		details := on.auditDetails(t, "model.package_download")
		if len(details) != 2 {
			t.Fatalf("model.package_download 审计=%d 条 want 2（%v）", len(details), details)
		}
		joined := strings.Join(details, "|")
		for _, want := range []string{"version=" + wantLabel, "version=" + fileLabel} {
			if !strings.Contains(joined, want) {
				t.Fatalf("审计 detail=%v 缺少 %q（目录包请求 1.9、单文件请求 1.0）", details, want)
			}
		}
		if strings.Contains(joined, "version=1.10") {
			t.Fatalf("审计 detail=%v 记成了组代表 1.10，而不是本次请求的版本", details)
		}
	})

	// 7) 备注预填：清单声明引擎要求 → 新建模型带上备注；用户改过之后重扫不覆盖。
	t.Run("清单引擎要求预填备注且重扫不覆盖", func(t *testing.T) {
		e := newEnv(t)
		e.seedAdmin(t)
		admin := e.login("admin", "admin-password-123")
		rating := e.seedTag("all-ages", domain.TagRating)

		root := t.TempDir()
		pkg := filepath.Join(root, "清单_1.0")
		writePlainModelDir(t, pkg)
		// manifest.json 才是引擎要求的来源（formats.isManifestFile 只认这个文件名）。
		// min_engine_version 优先于 format_version：两者都给，用来证明取的是前者。
		if err := os.WriteFile(filepath.Join(pkg, "manifest.json"),
			[]byte(`{"format_version":"1.20.0","min_engine_version":"1.20.10"}`), 0o644); err != nil {
			t.Fatalf("写 manifest.json: %v", err)
		}

		created := createRootAndScan(t, e, admin, root)
		waitReviews(t, admin, 1)
		e.approvePending(t, admin, rating)

		items := listModels(t, admin, "")
		if len(items) != 1 {
			t.Fatalf("列表=%d 条 want 1：%v", len(items), fingerprints(items))
		}
		id := items[0].ID
		const wantNotes = "引擎要求：≥ 1.20.10"
		if got := modelDetailOf(t, admin, id).Notes; got != wantNotes {
			t.Fatalf("预填备注=%q want %q（清单里 min_engine_version=1.20.10）", got, wantNotes)
		}

		// 用户改写备注：这是"重扫不覆盖"的分界线。
		const userNotes = "用户改写：需要 1.21 实验版"
		fresh := modelDetailOf(t, admin, id).RowVersion
		admin.DoH(http.MethodPatch, "/api/v1/models/"+string(id), map[string]any{
			"notes": userNotes,
		}, map[string]string{"If-Match": modelETag(id, fresh)}).
			mustStatus(t, http.StatusOK, "改写备注")

		// 只动 mtime：要让 ingest 真的重跑，但不动包内容（预填输入保持不变）。
		touchFile(t, filepath.Join(pkg, "geometry.json"))
		rescanRoot(t, e, admin, created.ID)
		e.waitJobsIdle(t, "备注重扫")
		// 重扫把来源送回待审；批准后再读备注，确认写入方没有把它盖回引擎要求。
		approveAllPending(t, e, admin, rating)

		if got := modelDetailOf(t, admin, id).Notes; got != userNotes {
			t.Fatalf("重扫后备注=%q want %q（备注预填只该写新模型，不能覆盖用户编辑）", got, userNotes)
		}
	})
}

// TestVersioningMergeDuplicateVersionLabels 锁定"重复版本号"校验不能当隐藏成员的预言机。
//
// 现场：目标组有 1.0/1.9/1.10 三个版本，其中 1.0 被受限标签挡住（对当前主体不可见）。
// 另一个组的模型（别模型 1.0/1.9）要并进来：
//   - 1.9 与**可见**成员重复；
//   - 1.0 只与**不可见**成员重复。
//
// 两次响应必须**完全一致**（同 409、同 code、同 body），且都不含版本号。
// 旧实现让隐藏重复回通用 CONFLICT、可见重复回 DUPLICATE_VERSION——两码一比就是
// "组里有个我看不见的成员占了这个号"的精确 1 bit，注释说的"不透露"其实正是泄漏。
//
// 两种冲突都必须不写库：成员数与 group.merge 审计都不变。
func TestVersioningMergeDuplicateVersionLabels(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)
	set := newVersionSet(t, e, admin, rating, false)

	// 目标组：把 1.0 挂上只允许别的组的受限标签 → 对管理员不可见（管理员没有组）。
	allowed := e.seedGroup("merge-dup-allowed")
	restricted := e.seedTag("merge-dup-restricted", domain.TagCustom)
	e.setPolicy(restricted, allowed)
	e.tagModelDirect(t, set.byLabel["1.0"], restricted)

	// 另一个根：同名的另一个模型（组键/标题都不同），两个版本 1.0 / 1.9。
	root := t.TempDir()
	for _, label := range []string{"1.0", "1.9"} {
		writePlainModelDir(t, filepath.Join(root, "别模型_"+label))
	}
	createRootAndScan(t, e, admin, root)
	waitReviews(t, admin, 2)
	e.approvePending(t, admin, rating)

	incoming := map[string]domain.ModelID{}
	for _, it := range listModels(t, admin, "?grouped=false&limit=50") {
		if it.GroupTitle == "别模型" {
			incoming[it.VersionLabel] = it.ID
		}
	}
	if incoming["1.0"] == "" || incoming["1.9"] == "" {
		t.Fatalf("装置不成立：别模型 缺少版本（现有 %v / 组标题见 %v）",
			labelsOfModels(t, admin), fingerprints(listModels(t, admin, "?grouped=false&limit=50")))
	}

	group := groupByTitle(t, admin, "模型")
	before := group.MemberCount
	auditBefore := len(e.auditDetails(t, "group.merge"))

	mergeOne := func(modelID domain.ModelID) resp {
		return admin.Do(http.MethodPost, "/api/v1/admin/model-groups/"+string(group.ID)+"/members",
			map[string]any{"modelIds": []domain.ModelID{modelID}})
	}

	// 隐藏重复：只与不可见成员重复。
	hidden := mergeOne(incoming["1.0"])
	hidden.mustStatus(t, http.StatusConflict, "并入与隐藏成员重复的版本号")
	if code := apiErrorCode(t, hidden); code != "DUPLICATE_VERSION" {
		t.Fatalf("隐藏重复 code=%q want DUPLICATE_VERSION（body=%s）", code, truncate(hidden.Body))
	}
	if bytes.Contains(hidden.Body, []byte("1.0")) {
		t.Fatalf("409 响应体泄露了隐藏成员的版本号：%s", truncate(hidden.Body))
	}

	// 可见重复：同一条出口。
	visible := mergeOne(incoming["1.9"])
	visible.mustStatus(t, http.StatusConflict, "并入与可见成员重复的版本号")
	if code := apiErrorCode(t, visible); code != "DUPLICATE_VERSION" {
		t.Fatalf("可见重复 code=%q want DUPLICATE_VERSION（body=%s）", code, truncate(visible.Body))
	}

	// 最强形式：两种形状的响应体必须逐字节相同（只差 requestId 的话也算可区分，
	// 所以按去掉 requestId 后的 JSON 比较）。
	if a, b := errorBodyWithoutRequestID(t, hidden), errorBodyWithoutRequestID(t, visible); a != b {
		t.Fatalf("两种重复的响应可区分，等于泄露隐藏成员是否占用了该版本号：\n  hidden:  %s\n  visible: %s", a, b)
	}

	// 两种冲突都没有写库：成员数不变，也没有 group.merge 审计。
	if got := groupByTitle(t, admin, "模型").MemberCount; got != before {
		t.Fatalf("冲突后 memberCount=%d want %d（冲突不得写入）", got, before)
	}
	if got := len(e.auditDetails(t, "group.merge")); got != auditBefore {
		t.Fatalf("冲突写了 %d 条 group.merge 审计（冲突前 %d 条）", got, auditBefore)
	}
}

// splitSuffixForTest 是拆出新组的标题后缀（与 app.splitTitleSuffix 同文案）。
//
// 这里复制一份字面量而不是导出内部常量：它是**用户可见文案**，本用例断言的是
// "管理员在组列表里看到「模型（拆分）」"，而不是"某个常量等于它"。
const splitSuffixForTest = "（拆分）"

// ---- 断言小工具 ----

// assertCurrentOnly 断言 isCurrent 只在 requested 那一行成立（且恰好一行）。
func assertCurrentOnly(t *testing.T, versions []domain.ModelVersion, requested domain.ModelID) {
	t.Helper()
	hits := 0
	for _, v := range versions {
		if v.IsCurrent {
			hits++
			if v.ModelID != requested {
				t.Fatalf("isCurrent 命中了 %s，但请求的是 %s（版本列表顺序 %v）",
					v.ModelID, requested, versionLabels(versions))
			}
		}
	}
	if hits != 1 {
		t.Fatalf("isCurrent 命中 %d 行 want 1（请求 %s，版本列表 %v）", hits, requested, versionLabels(versions))
	}
}

// groupByTitle 按标题找模型组；找不到直接失败并打印现有组。
func groupByTitle(t *testing.T, s *session, title string) domain.ModelGroup {
	t.Helper()
	groups := listModelGroupsOf(t, s)
	for _, g := range groups {
		if g.Title == title {
			return g
		}
	}
	t.Fatalf("找不到标题为 %q 的模型组（现有 %v）", title, groupFingerprints(groups))
	return domain.ModelGroup{}
}

// approveAllPending 批准当前全部待审条目（重扫后使用）。
//
// 重扫会把变化的来源送回待审（设计稿 §5.1），所以"重扫之后还能不能在列表里看到它"
// 必须先经过一次批准——否则断言只是在测"待审不可见"，与本用例无关。
func approveAllPending(t *testing.T, e *env, s *session, rating domain.TagID) {
	t.Helper()
	// 等到确实出现待审条目：重扫的 ingest 是异步作业，直接读可能拿到空列表。
	var items []domain.ReviewItem
	ok := waitUntil(func() bool {
		var page []domain.ReviewItem
		if r := s.GetJSON("/api/v1/admin/reviews", &page); r.Status != http.StatusOK {
			return false
		}
		items = page
		return len(page) > 0
	})
	if !ok {
		t.Fatal("重扫后没有产生待审条目（ingest 没有重跑？那么本断言什么也没证明）")
	}
	for _, item := range items {
		e.approveReview(t, s, item, rating)
	}
	// 批准也要等落库完成：随后的列表断言依赖发布状态。
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		return s.GetJSON("/api/v1/admin/reviews", &page).Status == http.StatusOK && len(page) == 0
	}) {
		t.Fatal("批准后仍有待审条目")
	}
}

// fingerprints 把列表条目压成多行文本（失败信息用）。
func fingerprints(items []domain.ModelSummary) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, summaryFingerprint(it))
	}
	return out
}

// groupFingerprints 把模型组压成可读文本（失败信息用）。
func groupFingerprints(groups []domain.ModelGroup) []string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		out = append(out, fmt.Sprintf("id=%s title=%q key=%q members=%d", g.ID, g.Title, g.GroupKey, g.MemberCount))
	}
	return out
}

// firstCount 返回首条的版本数（空列表返回 -1，让失败信息更直白）。
func firstCount(items []domain.ModelSummary) int {
	if len(items) == 0 {
		return -1
	}
	return items[0].VersionCount
}

// rfc5987Name 从 Content-Disposition 的 filename*=UTF-8”<pct> 里解出原始文件名。
//
// 为什么解而不是比字面量：服务端按 RFC 5987 对非 ASCII 做百分号编码，
// 直接比较 `%E5%8D%95…` 会把"编码口径变了"当成"文件名错了"；
// 解回原文再比，断言的是用户真正拿到的文件名。
func rfc5987Name(t *testing.T, cd string) string {
	t.Helper()
	const marker = "filename*=UTF-8''"
	i := strings.Index(cd, marker)
	if i < 0 {
		t.Fatalf("Content-Disposition=%q 没有 RFC 6266 的 filename*=UTF-8''（中文名会落成乱码）", cd)
	}
	raw := cd[i+len(marker):]
	if j := strings.IndexByte(raw, ';'); j >= 0 {
		raw = raw[:j]
	}
	decoded, err := url.PathUnescape(strings.TrimSpace(raw))
	if err != nil {
		t.Fatalf("Content-Disposition=%q 的 filename* 不是合法的百分号编码：%v", cd, err)
	}
	return decoded
}

// errorBodyWithoutRequestID 返回去掉 requestId 后的错误体 JSON（用于比较两种响应是否可区分）。
//
// 为什么要去掉 requestId：它每次请求都不同，直接比原串永远不等；而"除 requestId 之外
// 完全一致"正是"不可区分"的定义。
func errorBodyWithoutRequestID(t *testing.T, r resp) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatalf("decode error body %q: %v", truncate(r.Body), err)
	}
	delete(body, "requestId")
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("re-encode error body: %v", err)
	}
	return string(raw)
}
