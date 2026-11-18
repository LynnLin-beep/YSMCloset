package acceptance

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// nowUTC 返回统一精度的当前时间。
func nowUTC() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// itoa 是本地整数格式化，避免为一行代码引入 import 冲突。
func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// mustUserID 按用户名查 ID。
func mustUserID(t *testing.T, e *env, username string) domain.UserID {
	t.Helper()
	var id domain.UserID
	if err := e.rt.DB.WithTx(context.Background(), func(ctx context.Context, tx app.Tx) error {
		u, err := tx.Identities().UserByUsername(ctx, username)
		if err != nil {
			return err
		}
		id = u.ID
		return nil
	}); err != nil {
		t.Fatalf("lookup user %s: %v", username, err)
	}
	return id
}

// newClient 返回一个全新 Cookie Jar 的客户端（用于未登录请求）。
func newClient(t *testing.T, e *env) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	return &http.Client{Jar: jar, Transport: e.srv.Client().Transport}
}

// seedEditor 创建编辑者账户并返回其 ID。
func (e *env) seedEditor(t *testing.T) domain.UserID {
	t.Helper()
	return e.seedUser("editor", "editor-password-123", domain.RoleEditor)
}

// seedAdmin 创建管理员账户并返回其 ID。
func (e *env) seedAdmin(t *testing.T) domain.UserID {
	t.Helper()
	return e.seedUser("admin", "admin-password-123", domain.RoleAdmin)
}

// countRows 用独立只读连接计数（WAL 允许并发读；不占用服务的单写连接）。
func countRows(t *testing.T, e *env, query string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.dataDir, "ymm.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open readonly db: %v", err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

// TestMain 预构建 ymm-worker 并注入 YMM_WORKER_PATH：
// 解码链路需要真实子进程，测试不能在进程内伪造。
func TestMain(m *testing.M) {
	if os.Getenv("YMM_WORKER_PATH") == "" {
		dir, err := os.MkdirTemp("", "ymm-testbin")
		if err != nil {
			fmt.Fprintf(os.Stderr, "TestMain: mktemp: %v\n", err)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		bin := filepath.Join(dir, "ymm-worker")
		cmd := exec.Command("go", "build", "-o", bin, "../../cmd/ymm-worker")
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "TestMain: build ymm-worker: %v\n", err)
			os.Exit(1)
		}
		os.Setenv("YMM_WORKER_PATH", bin)
	}
	os.Exit(m.Run())
}
