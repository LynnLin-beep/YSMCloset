package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// TestScanSurvivesNonUTF8Filename 是一条**复现过的生产级故障**的回归。
//
// 现象（修复前实测）：目录里只要有一个 GBK 编码的文件名（`初音` 在 GBK 下是
// 0xb3 0xf5 0xd2 0xf4，在 UTF-8 下非法），扫描就把 rel_path 原样写进 utf8mb4 列，
// MariaDB 报 `Error 1366 Incorrect string value`，**整笔扫描事务回滚**：
//   - 作业状态 failed；
//   - 该根目录下连合法文件都一条进不了库（sources=0）；
//   - 用户看到的是驱动层的字节转义报错，完全不知道该怎么办。
//
// 现在：非法名字逐条跳过并点名（字节转义），合法文件照常入库，作业成功。
func TestScanSurvivesNonUTF8Filename(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "正常_1.0.ysm"), []byte("YSM3\x00\xaa"), 0o644); err != nil {
		t.Fatalf("write good: %v", err)
	}
	gbk := string([]byte{0xb3, 0xf5, 0xd2, 0xf4}) + "_2.0.ysm"
	if err := os.WriteFile(filepath.Join(root, gbk), []byte("YSM3\x00\xaa"), 0o644); err != nil {
		t.Fatalf("write gbk: %v", err)
	}

	var created domain.Root
	admin.Do(http.MethodPost, "/api/v1/admin/roots", map[string]any{"path": root}).
		mustStatus(t, http.StatusCreated, "create root").Decode(t, &created)

	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(created.ID)+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "scan").Decode(t, &accepted)

	if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
		var job domain.JobView
		admin.GetJSON("/api/v1/admin/jobs/"+string(accepted.JobID), &job).mustStatus(t, http.StatusOK, "job")
		t.Fatalf("扫描作业 state=%s lastError=%q（一个非法名字不该让整根失败）", state, job.LastError)
	}

	// 合法文件必须真的入库（修复前这里是 0）。
	if got := countRows(t, e, "SELECT COUNT(*) FROM sources WHERE root_id = '"+string(created.ID)+"'"); got != 1 {
		t.Fatalf("sources=%d, want 1（合法文件必须照常入库）", got)
	}
	// 并且能被 ingest 成待审条目（说明后续链路正常）。
	if !waitUntil(func() bool {
		var items []domain.ReviewItem
		_ = admin.GetJSON("/api/v1/admin/reviews", &items)
		return len(items) == 1
	}) {
		t.Fatal("合法文件没有进入待审队列")
	}
	// 任何地方都不该出现驱动层的 1366 报错。
	var job domain.JobView
	admin.GetJSON("/api/v1/admin/jobs/"+string(accepted.JobID), &job).mustStatus(t, http.StatusOK, "job")
	if job.LastError != "" {
		t.Fatalf("作业不该有错误：%q", job.LastError)
	}
}
