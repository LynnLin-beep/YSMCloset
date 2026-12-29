package acceptance

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// copyTree 递归复制目录（夹具不能就地修改）。
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy tree: %v", err)
	}
}

// sourceIDFor 按相对路径查来源 ID。
func (e *env) sourceIDFor(t *testing.T, relPath string) domain.SourceID {
	t.Helper()
	var id domain.SourceID
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		roots, err := tx.Roots().List(ctx)
		if err != nil {
			return err
		}
		for _, root := range roots {
			srcs, err := tx.Sources().ListByRoot(ctx, root.ID)
			if err != nil {
				return err
			}
			for _, s := range srcs {
				if s.RelPath == relPath {
					id = s.ID
					return nil
				}
			}
		}
		return domain.ErrNotFound
	}); err != nil {
		t.Fatalf("lookup source %s: %v", relPath, err)
	}
	return id
}

// TestPreviewBindingLifecycle 覆盖 M3 的「作者预览绑定」：
// 建立（锁定原包摘要）→ 重复建立被拒 → 手工撤销 → 原包内容变化导致自动失效。
func TestPreviewBindingLifecycle(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	// 两套夹具各自放进临时根：一个当「不可解码原包」，一个当「明文预览源」。
	work := t.TempDir()
	pkgRoot := filepath.Join(work, "pkg")
	plainRoot := filepath.Join(work, "plain")
	copyTree(t, fixtureDir(t, "plain-dir"), pkgRoot)
	copyTree(t, fixtureDir(t, "roulette"), plainRoot)

	// 未标记可信 → 只有索引，正好当「不可解码原包」。
	pkgItem := e.scanTrusted(t, admin, pkgRoot, false)
	// 标记可信 → 可解码，作为预览源。
	plainItem := e.scanTrusted(t, admin, plainRoot, true)
	_ = plainItem

	pkgSource := e.sourceIDFor(t, "alpha")
	plainSource := e.sourceIDFor(t, "rt")

	var binding domain.PreviewBinding
	admin.Do(http.MethodPost, "/api/v1/admin/bindings", map[string]any{
		"packageSourceId": string(pkgSource),
		"plainSourceId":   string(plainSource),
		"packageVersion":  "3",
	}).mustStatus(t, http.StatusCreated, "create binding").Decode(t, &binding)

	if binding.PackageDigest == "" {
		t.Fatal("binding must lock the package content digest")
	}
	if binding.InvalidatedAt != nil {
		t.Fatal("fresh binding must be active")
	}

	// 同一原包再绑一次：拒绝（不应悄悄覆盖旧绑定）。
	admin.Do(http.MethodPost, "/api/v1/admin/bindings", map[string]any{
		"packageSourceId": string(pkgSource),
		"plainSourceId":   string(plainSource),
	}).mustStatus(t, http.StatusPreconditionFailed, "duplicate binding")

	// 自绑自己：422
	admin.Do(http.MethodPost, "/api/v1/admin/bindings", map[string]any{
		"packageSourceId": string(pkgSource),
		"plainSourceId":   string(pkgSource),
	}).mustStatus(t, http.StatusUnprocessableEntity, "self binding")

	// 列表能看到它，且审计有记录
	var list []domain.PreviewBinding
	admin.GetJSON("/api/v1/admin/bindings", &list).mustStatus(t, http.StatusOK, "list bindings")
	if len(list) != 1 || list[0].ID != binding.ID {
		t.Fatalf("bindings list unexpected: %+v", list)
	}
	if n := countRows(t, e, "SELECT COUNT(*) FROM audit_events WHERE action='binding.create'"); n != 1 {
		t.Fatalf("binding.create audit=%d want 1", n)
	}

	// 原包内容变化 → 下一次 ingest 必须让绑定失效。
	target := filepath.Join(pkgRoot, "alpha", "geometry.json")
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read geometry: %v", err)
	}
	if err := os.WriteFile(target, append(raw, []byte("\n   ")...), 0o644); err != nil {
		t.Fatalf("touch geometry: %v", err)
	}
	// 目录摘要含 mtime，确保对账能看出变化。
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(target, later, later); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	var accepted struct {
		JobID domain.JobID `json:"jobId"`
	}
	admin.Do(http.MethodPost, "/api/v1/admin/roots/"+string(rootIDForPath(t, e, pkgRoot))+"/scans", nil).
		mustStatus(t, http.StatusAccepted, "rescan").Decode(t, &accepted)
	if state := e.waitForJob(admin, string(accepted.JobID)); state != domain.JobSucceeded {
		t.Fatalf("rescan job state=%s", state)
	}

	// ingest 由队列消费，等绑定被动失效。
	ok := waitUntil(func() bool {
		var items []domain.PreviewBinding
		if r := admin.GetJSON("/api/v1/admin/bindings", &items); r.Status != http.StatusOK {
			return false
		}
		return len(items) == 1 && items[0].InvalidatedAt != nil
	})
	if !ok {
		var items []domain.PreviewBinding
		admin.GetJSON("/api/v1/admin/bindings", &items)
		t.Fatalf("binding was not invalidated after package change: %+v", items)
	}
	var after []domain.PreviewBinding
	admin.GetJSON("/api/v1/admin/bindings", &after)
	if after[0].InvalidReason != "PACKAGE_DIGEST_CHANGED" {
		t.Fatalf("invalid reason=%q want PACKAGE_DIGEST_CHANGED", after[0].InvalidReason)
	}
	_ = pkgItem
}

// TestPreviewBindingRevoke 覆盖手工撤销与幂等语义。
func TestPreviewBindingRevoke(t *testing.T) {
	e := newEnv(t)
	e.seedAdmin(t)
	admin := e.login("admin", "admin-password-123")

	work := t.TempDir()
	pkgRoot := filepath.Join(work, "pkg")
	plainRoot := filepath.Join(work, "plain")
	copyTree(t, fixtureDir(t, "plain-dir"), pkgRoot)
	copyTree(t, fixtureDir(t, "roulette"), plainRoot)
	e.scanTrusted(t, admin, pkgRoot, false)
	e.scanTrusted(t, admin, plainRoot, true)

	pkgSource := e.sourceIDFor(t, "alpha")
	plainSource := e.sourceIDFor(t, "rt")
	var binding domain.PreviewBinding
	admin.Do(http.MethodPost, "/api/v1/admin/bindings", map[string]any{
		"packageSourceId": string(pkgSource),
		"plainSourceId":   string(plainSource),
	}).mustStatus(t, http.StatusCreated, "create").Decode(t, &binding)

	admin.Do(http.MethodDelete, "/api/v1/admin/bindings/"+binding.ID, nil).
		mustStatus(t, http.StatusNoContent, "revoke")
	// 再撤一次：幂等 204（不是 404，也不是 500）
	admin.Do(http.MethodDelete, "/api/v1/admin/bindings/"+binding.ID, nil).
		mustStatus(t, http.StatusNoContent, "revoke twice")
	// 不存在的绑定：404
	admin.Do(http.MethodDelete, "/api/v1/admin/bindings/bind_not_exist", nil).
		mustStatus(t, http.StatusNotFound, "revoke unknown")

	var list []domain.PreviewBinding
	admin.GetJSON("/api/v1/admin/bindings", &list)
	if len(list) != 1 || list[0].InvalidReason != "REVOKED_BY_ADMIN" {
		t.Fatalf("unexpected bindings: %+v", list)
	}
}
