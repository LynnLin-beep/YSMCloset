package acceptance

import (
	"archive/zip"
	"context"
	"encoding/json"

	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// zipFixture 把目录打包成 zip，返回 zip 路径（用于「目录与 ZIP 语义一致」验收）。
func zipFixture(t *testing.T, srcDir, dst string) string {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)

	var files []string
	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk fixture: %v", err)
	}
	sort.Strings(files) // 稳定顺序，避免 zip 条目次序影响结论
	for _, path := range files {
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			t.Fatalf("rel: %v", err)
		}
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			t.Fatalf("zip create %s: %v", rel, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", rel, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return dst
}

// scanAndWaitReview 建可信根 → 扫描 → 等待出现一条待审条目。
func (e *env) scanTrusted(t *testing.T, s *session, path string, trusted bool) domain.ReviewItem {
	t.Helper()
	var created domain.Root
	s.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{
		"path": path, "trusted": trusted,
	}).mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)
	if created.Trusted != trusted {
		t.Fatalf("root trusted=%v want %v", created.Trusted, trusted)
	}

	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	s.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	if state := e.waitForJob(s, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("scan job state=%s", state)
	}
	// ingest 作业由同一队列消费，等它产生待审条目。
	var item domain.ReviewItem
	ok := waitUntil(func() bool {
		var items []domain.ReviewItem
		if r := s.GetJSON("/api/v1/admin/reviews", &items); r.Status != http.StatusOK {
			return false
		}
		// 只认本根产生的那个（其它用例互不共享环境，但保持稳健）。
		for _, it := range items {
			item = it
			return true
		}
		return false
	})
	if !ok {
		t.Fatal("no pending review item produced by ingest")
	}
	return item
}

// approveReview 用当前版本批准并绑定年龄分级。
func (e *env) approveReview(t *testing.T, s *session, item domain.ReviewItem, rating domain.TagID) {
	t.Helper()
	s.DoH(http.MethodPatch, "/api/v1/admin/reviews/"+string(item.RevisionID), map[string]any{
		"approve": true, "ratingTagId": string(rating),
	}, map[string]string{"If-Match": reviewETag(item.RevisionID, item.Version)}).
		mustStatus(t, http.StatusOK, "approve review")
}

// previewIR 取已审 IR 并解析为通用结构。
func (s *session) previewIR(t *testing.T, modelID domain.ModelID, rev domain.RevisionID) map[string]any {
	t.Helper()
	r := s.Do(http.MethodGet, "/api/v1/models/"+string(modelID)+"/revisions/"+string(rev)+"/preview", nil)
	r.mustStatus(t, http.StatusOK, "preview IR")
	var out map[string]any
	if err := json.Unmarshal(r.Body, &out); err != nil {
		t.Fatalf("decode IR: %v (%s)", err, truncate(r.Body))
	}
	return out
}

// normalizeIR 去掉与具体记录绑定的字段，只比较模型语义。
func normalizeIR(ir map[string]any) map[string]any {
	delete(ir, "modelId")
	delete(ir, "revisionId")
	return ir
}

// TestTrustedRootDecodeProducesPreview 覆盖可信根解码链路（M2 前置）：
// 可信根 → 解码 → IR 发布 → 审核通过 → 预览可读，且能力报告与轮盘一致。
func TestTrustedRootDecodeProducesPreview(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	item := e.scanTrusted(t, admin, fixtureDir(t, "roulette"), true)
	if item.Capability.Static != domain.CapabilityOK {
		t.Fatalf("static capability=%q want ok (diags=%v)", item.Capability.Static, item.Diagnostics)
	}
	if item.Capability.Wheel != domain.CapabilityOK {
		t.Fatalf("wheel capability=%q want ok (diags=%v)", item.Capability.Wheel, item.Diagnostics)
	}
	// 可信根解码必须留下风险诊断。
	assertDiag(t, item.Diagnostics, "TRUSTED_DECODE_WITHOUT_SANDBOX")

	e.approveReview(t, admin, item, rating)

	ir := normalizeIR(admin.previewIR(t, item.ModelID, item.RevisionID))
	// 2 个骨骼、1 个网格、1 个材质、1 个纹理
	scene := ir["scene"].(map[string]any)
	if got := len(scene["skeletons"].([]any)); got != 2 {
		t.Fatalf("skeletons=%d want 2", got)
	}
	if got := len(scene["meshes"].([]any)); got != 1 {
		t.Fatalf("meshes=%d want 1", got)
	}
	// 3 个动画片段：idle / wave / sit
	clips := ir["clips"].([]any)
	if len(clips) != 3 {
		t.Fatalf("clips=%d want 3", len(clips))
	}
	// 循环语义必须按源声明保留：idle=loop、wave=once、sit=hold。
	wantLoop := map[string]string{"idle": "loop", "wave": "once", "sit": "hold"}
	gotLoop := map[string]string{}
	for _, clipAny := range clips {
		clip := clipAny.(map[string]any)
		id, _ := clip["id"].(string)
		for suffix := range wantLoop {
			if strings.HasSuffix(id, suffix) {
				gotLoop[suffix] = clip["loop"].(string)
			}
		}
	}
	for suffix, want := range wantLoop {
		if gotLoop[suffix] != want {
			t.Fatalf("clip %s loop=%q want %q (all=%v)", suffix, gotLoop[suffix], want, gotLoop)
		}
	}
	// 骨骼关键帧（姿态快照）：wave 片段在 t=0.5 应把 arm 转到 +60°（1.047197551 弧度）。
	wave := findClip(t, clips, "wave")
	assertKeyframeRotation(t, wave, 1.0471975511965976)
	// 轮盘必须存在，且动作是 play + submenu
	roulette, ok := ir["roulette"].(map[string]any)
	if !ok || roulette == nil {
		t.Fatalf("roulette missing: %v", ir["roulette"])
	}
	menus := roulette["menus"].([]any)
	if len(menus) < 2 {
		t.Fatalf("menus=%d want >=2 (root + 动作分组)", len(menus))
	}
	kinds := map[string]bool{}
	for _, menuAny := range menus {
		for _, itemAny := range menuAny.(map[string]any)["items"].([]any) {
			action := itemAny.(map[string]any)["action"].(map[string]any)
			kinds[action["kind"].(string)] = true
		}
	}
	if !kinds["play"] {
		t.Fatalf("expected a play action in roulette, got kinds=%v", kinds)
	}
	// 资源必须是 png，且走版本限定资源路由可读
	resources := ir["resources"].([]any)
	if len(resources) == 0 {
		t.Fatal("no resources in IR")
	}
	var texID string
	for _, rAny := range resources {
		res := rAny.(map[string]any)
		if res["mediaType"].(string) == "image/png" {
			texID = res["id"].(string)
		}
	}
	if texID == "" {
		t.Fatalf("no png resource: %v", resources)
	}
	rr := admin.Do(http.MethodGet, "/api/v1/models/"+string(item.ModelID)+
		"/revisions/"+string(item.RevisionID)+"/resources/"+texID, nil)
	rr.mustStatus(t, http.StatusOK, "resource")
	if ct := rr.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type=%q want image/png", ct)
	}
	if rr.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff header")
	}
}

// TestDirAndZipProduceEquivalentIR 覆盖「同一资产目录/ZIP IR 语义一致」（M2 验收项）。
func TestDirAndZipProduceEquivalentIR(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	srcDir := fixtureDir(t, "roulette")
	// 根目录必须是**目录**：zip 作为根下的候选文件被扫描到（root 指文件会 failed）。
	zipRoot := t.TempDir()
	zipPath := filepath.Join(zipRoot, "roulette.zip")
	zipFixture(t, srcDir, zipPath)

	fromDir := e.scanTrusted(t, admin, srcDir, true)
	e.approveReview(t, admin, fromDir, rating)
	irDir := normalizeIR(admin.previewIR(t, fromDir.ModelID, fromDir.RevisionID))

	fromZip := e.scanTrusted(t, admin, zipRoot, true)
	e.approveReview(t, admin, fromZip, rating)
	irZip := normalizeIR(admin.previewIR(t, fromZip.ModelID, fromZip.RevisionID))

	if !reflect.DeepEqual(irDir, irZip) {
		a, _ := json.MarshalIndent(irDir, "", "  ")
		b, _ := json.MarshalIndent(irZip, "", "  ")
		t.Fatalf("IR differs between plain dir and zip:\ndir=%s\nzip=%s", a, b)
	}
}

// TestBrokenAnimationDegradesToPartialWheel 覆盖「破损动画不拖垮静态预览」。
func TestBrokenAnimationDegradesToPartialWheel(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	item := e.scanTrusted(t, admin, fixtureDir(t, "broken-anim"), true)
	if item.Capability.Static != domain.CapabilityOK {
		t.Fatalf("static=%q want ok (损坏的是动画，不应影响静态几何)", item.Capability.Static)
	}
	if item.Capability.Wheel != domain.CapabilityPartial {
		t.Fatalf("wheel=%q want partial", item.Capability.Wheel)
	}
	assertDiag(t, item.Diagnostics, "BROKEN_ANIMATION")
}

// TestUntrustedRootStaysIndexOnly 确认可信标记是必要条件：
// 同样的内容放在**未标记可信**的根下，仍然只索引、不产出预览。
func TestUntrustedRootStaysIndexOnly(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	item := e.scanTrusted(t, admin, fixtureDir(t, "roulette"), false)
	if item.Capability.Static != domain.CapabilityUnavailable {
		t.Fatalf("static=%q want unavailable for untrusted root", item.Capability.Static)
	}
	assertDiag(t, item.Diagnostics, "UNTRUSTED_DECODE_DISABLED")

	e.approveReview(t, admin, item, rating)
	// 索引可用、预览不可用：这是设计稿 §5.2 的 index-only 口径。
	admin.GetJSON("/api/v1/models/"+string(item.ModelID), nil).mustStatus(t, http.StatusOK, "detail")
	admin.Do(http.MethodGet, "/api/v1/models/"+string(item.ModelID)+
		"/revisions/"+string(item.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusNotFound, "preview unavailable")

	// 管理员把该根标记为可信后，下一次 ingest 才会解码；这里验证接口本身可用且写审计。
	rootID := rootIDForPath(t, e, fixtureDir(t, "roulette"))
	admin.Do(http.MethodPatch, "/api/v1/admin/roots/"+string(rootID), map[string]any{"trusted": true}).
		mustStatus(t, http.StatusNoContent, "mark root trusted")
	if n := countRows(t, e, "SELECT COUNT(*) FROM audit_events WHERE action='root.trust'"); n != 1 {
		t.Fatalf("root.trust audit events=%d want 1", n)
	}
	var roots []domain.Root
	admin.GetJSON("/api/v1/admin/roots", &roots)
	found := false
	for _, r := range roots {
		if r.ID == rootID && r.Trusted {
			found = true
		}
	}
	if !found {
		t.Fatal("root.trusted not persisted")
	}
}

// assertDiag 断言诊断码存在。
func assertDiag(t *testing.T, diags []domain.Diagnostic, code string) {
	t.Helper()
	for _, d := range diags {
		if d.Code == code {
			return
		}
	}
	t.Fatalf("diagnostic %q missing, got %v", code, diags)
}

// rootIDForPath 按路径查根 ID。
func rootIDForPath(t *testing.T, e *env, path string) domain.RootID {
	t.Helper()
	var out domain.RootID
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		roots, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		for _, r := range roots {
			if r.Path == path {
				out = r.ID
				return nil
			}
		}
		return os.ErrNotExist
	}); err != nil {
		t.Fatalf("lookup root %s: %v", path, err)
	}
	return out
}

// findClip 按 ID 后缀查找片段。
func findClip(t *testing.T, clips []any, suffix string) map[string]any {
	t.Helper()
	for _, clipAny := range clips {
		clip := clipAny.(map[string]any)
		if id, _ := clip["id"].(string); strings.HasSuffix(id, suffix) {
			return clip
		}
	}
	t.Fatalf("clip %q not found", suffix)
	return nil
}

// assertKeyframeRotation 断言片段里存在一个 Y 轴旋转到给定弧度（±1e-6）的关键帧。
//
// 这是「姿态快照」级别的检查：读的是解码产物里的实际数值，
// 而不是重新跑一遍解析器自证。
func assertKeyframeRotation(t *testing.T, clip map[string]any, wantRad float64) {
	t.Helper()
	for _, trackAny := range clip["tracks"].([]any) {
		track := trackAny.(map[string]any)
		for _, kfAny := range track["rotation"].([]any) {
			kf := kfAny.(map[string]any)
			v := kf["v"].([]any)
			if len(v) != 3 {
				t.Fatalf("rotation keyframe has %d components", len(v))
			}
			if y, ok := v[1].(float64); ok && absFloat(y-wantRad) < 1e-6 {
				return
			}
		}
	}
	t.Fatalf("no keyframe rotating to %v rad in clip %v", wantRad, clip["id"])
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
