package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// writeYSM 构造合成 `.ysm` 字节流（本工具约定的头部，不是官方格式样本）。
func writeYSM(t *testing.T, path string, body ...byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write ysm %s: %v", path, err)
	}
}

// TestYSMBucketsStayIndexOnly 覆盖 M3 验收的第 3 条：
// `.ysm`（含受保护与未知版本）只能按「仅索引」口径验收，不声称可播放、也不判损坏。
func TestYSMBucketsStayIndexOnly(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	// 受保护容器：YSM3 + 终止符 + 标记位 0x01
	writeYSM(t, filepath.Join(root, "protected.ysm"), 'Y', 'S', 'M', '3', 0x00, 0x01, 0xAA, 0xBB)
	// 未知版本：版本字节是字母
	writeYSM(t, filepath.Join(root, "unknown-version.ysm"), 'Y', 'S', 'M', 'X', 0x00, 0x10, 0x20)
	// 只有魔数、没有版本字节
	writeYSM(t, filepath.Join(root, "truncated.ysm"), 'Y', 'S', 'M')

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)

	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("scan job state=%s", state)
	}

	// 三个容器都应产生待审条目（可索引 = 已登记），且都不产生预览能力。
	var items []domain.ReviewItem
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		if r := admin.GetJSON("/api/v1/admin/reviews", &page); r.Status != http.StatusOK {
			return false
		}
		items = page
		return len(page) == 3
	}) {
		t.Fatalf("expected 3 indexed .ysm candidates, got %d", len(items))
	}

	byName := map[string]domain.ReviewItem{}
	for _, it := range items {
		byName[it.DisplayName] = it
	}
	for _, name := range []string{"protected.ysm", "unknown-version.ysm", "truncated.ysm"} {
		it, ok := byName[name]
		if !ok {
			t.Fatalf("missing review item for %s (got %v)", name, keysOf(byName))
		}
		if it.Capability.Indexed != domain.CapabilityOK {
			t.Fatalf("%s: indexed=%q want ok", name, it.Capability.Indexed)
		}
		if it.Capability.Static != domain.CapabilityUnavailable || it.Capability.Wheel != domain.CapabilityUnavailable {
			t.Fatalf("%s: static/wheel=%q/%q want unavailable",
				name, it.Capability.Static, it.Capability.Wheel)
		}
	}

	// 受保护容器必须给出 PROTECTED_PACKAGE，并且不是「损坏」。
	assertDiag(t, byName["protected.ysm"].Diagnostics, "PROTECTED_PACKAGE")
	for _, name := range []string{"protected.ysm", "unknown-version.ysm", "truncated.ysm"} {
		for _, d := range byName[name].Diagnostics {
			if d.Code == "DECODE_FAILED" && name == "protected.ysm" {
				t.Fatalf("protected container must not be treated as decode failure: %v", d)
			}
		}
	}
	// 未知版本与只有魔数的容器：家族仍应识别为 ysm（而不是 unknown/损坏）。
	if got := byName["unknown-version.ysm"].FormatFamily; got != string(domain.FileYSM) {
		t.Fatalf("unknown version family=%q want ysm", got)
	}
}

// TestYSMProtectedApproveKeepsPreviewUnavailable 覆盖受保护容器批准后的对外表现：
// 可见、可检索、但预览 404（PREVIEW_UNAVAILABLE 原因），绝不因受保护而 500。
func TestYSMProtectedApproveKeepsPreviewUnavailable(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")
	e.seedUser("viewer", "viewer-password-123", domain.RoleViewer)
	viewer := e.login("viewer", "viewer-password-123")
	rating := e.seedTag("all-ages", domain.TagRating)

	root := t.TempDir()
	writeYSM(t, filepath.Join(root, "locked.ysm"), 'Y', 'S', 'M', '3', 0x00, 0x01, 0x01, 0x01)

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "root").Decode(t, &created)
	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)
	e.waitForJob(admin, string(accepted.JobID))

	var item domain.ReviewItem
	if !waitUntil(func() bool {
		var page []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &page)
		if len(page) == 1 {
			item = page[0]
			return true
		}
		return false
	}) {
		t.Fatal("no review item for protected container")
	}
	e.approveReview(t, admin, item, rating)

	var page struct {
		Items []domain.ModelSummary `json:"items"`
	}
	viewer.GetJSON("/api/v1/models", &page).mustStatus(t, http.StatusOK, "search")
	if len(page.Items) != 1 {
		t.Fatalf("protected model not visible after approval: %d", len(page.Items))
	}
	if page.Items[0].PreviewUnavailableReason == "" {
		t.Fatal("expected PREVIEW_UNAVAILABLE reason on indexed-only model")
	}
	viewer.Do(http.MethodGet, "/api/v1/models/"+string(item.ModelID)+
		"/revisions/"+string(item.RevisionID)+"/preview", nil).
		mustStatus(t, http.StatusNotFound, "preview for protected container")
}

// keysOf 返回 map 的键（仅用于失败信息）。
func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
