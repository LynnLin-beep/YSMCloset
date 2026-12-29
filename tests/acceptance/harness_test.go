package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
	"github.com/LynnLin-beep/YSMCloset/internal/identity"
	"github.com/LynnLin-beep/YSMCloset/internal/wire"
	"github.com/LynnLin-beep/YSMCloset/tests/testdb"
)

// env 是一个进程内的完整服务：真实 SQLite、真实适配器、httptest 服务器、真实作业循环。
type env struct {
	t       *testing.T
	rt      *wire.Runtime
	srv     *httptest.Server
	dataDir string
	dsn     string
}

// newEnv 组装运行时并启动测试服务器。
func newEnv(t *testing.T) *env {
	t.Helper()
	dataDir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := testdb.Create(t)
	rt, err := wire.Build(wire.Options{DSN: dsn, DataDir: dataDir, Logger: logger})
	if err != nil {
		t.Fatalf("wire.Build: %v", err)
	}
	t.Cleanup(func() { _ = rt.DB.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = rt.RunJobLoop(ctx, "test") }()

	mux := http.NewServeMux()
	mux.Handle("/api/v1/", httpapi.New(rt.App, httpapi.Config{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return &env{t: t, rt: rt, srv: srv, dataDir: dataDir, dsn: dsn}
}

// resp 是解析后的 HTTP 响应。
type resp struct {
	Status int
	Body   []byte
	Header http.Header
}

// Decode 把响应体解析到 v。
func (r resp) Decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("decode response %s: %v", string(r.Body), err)
	}
}

// do 用给定 client 发起请求（每个会话各自一份 Cookie Jar）。
func (e *env) do(c *http.Client, method, path string, body any, hdr map[string]string) resp {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatalf("read body: %v", err)
	}
	return resp{Status: res.StatusCode, Body: raw, Header: res.Header}
}

// login 以给定账户登录并抓取 CSRF token。
//
// 每个会话使用独立的 Cookie Jar：共用 jar 会让后登录的账户覆盖前一个的会话
// cookie，制造「身份悄悄变成另一个人」的测试假象。
func (e *env) login(username, password string) *session {
	e.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		e.t.Fatalf("cookie jar: %v", err)
	}
	cl := &http.Client{Jar: jar, Transport: e.srv.Client().Transport}
	res := e.do(cl, http.MethodPost, "/api/v1/sessions", map[string]string{
		"username": username, "password": password,
	}, nil)
	if res.Status != http.StatusOK {
		e.t.Fatalf("login %s: status=%d body=%s", username, res.Status, truncate(res.Body))
	}
	s := &session{e: e, client: cl}
	for _, c := range jar.Cookies(mustURL(e.t, e.srv.URL)) {
		if c.Name == "ysmcloset_csrf" {
			s.csrf = c.Value
		}
	}
	if s.csrf == "" {
		e.t.Fatal("login did not set ysmcloset_csrf cookie")
	}
	return s
}

// session 是一个已登录主体，持有自己的 Cookie Jar 与 CSRF token。
type session struct {
	e      *env
	client *http.Client
	csrf   string
}

// Do 以该会话发起请求；写请求自动带 CSRF token。
func (s *session) Do(method, path string, body any) resp {
	s.e.t.Helper()
	return s.DoH(method, path, body, nil)
}

// DoH 与 Do 相同，但允许附加请求头（如 If-Match）。
func (s *session) DoH(method, path string, body any, extra map[string]string) resp {
	s.e.t.Helper()
	hdr := map[string]string{}
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		hdr["X-CSRF-Token"] = s.csrf
	}
	for k, v := range extra {
		hdr[k] = v
	}
	return s.e.do(s.client, method, path, body, hdr)
}

// GetJSON 是 GET + 解码的便捷封装。
func (s *session) GetJSON(path string, v any) resp {
	s.e.t.Helper()
	r := s.Do(http.MethodGet, path, nil)
	// 错误响应也要解码：客户端需要读到 code（如 CURSOR_STALE）。
	if v != nil && len(r.Body) > 0 {
		r.Decode(s.e.t, v)
	}
	return r
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return u
}

// mustStatus 断言状态码。
func (r resp) mustStatus(t *testing.T, want int, why string) resp {
	t.Helper()
	if r.Status != want {
		t.Fatalf("%s: status=%d want %d body=%s", why, r.Status, want, truncate(r.Body))
	}
	return r
}

func truncate(b []byte) string {
	const max = 600
	s := string(b)
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}

// fixtureDir 返回合成样本目录（相对仓库 fixtures/synthetic）的绝对路径。
func fixtureDir(t *testing.T, rel string) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	abs, err := filepath.Abs(filepath.Join(wd, "..", "..", "fixtures", "synthetic", rel))
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	return abs
}

// ---- 直接写数据库的辅助（等价于 ysmcloset user-init，不走 HTTP） ----

// seedUser 在数据库中创建账户；口令使用生产 Argon2id 实现。
func (e *env) seedUser(username, password string, role domain.Role, groups ...string) domain.UserID {
	e.t.Helper()
	hasher := identity.NewHasher()
	hash, err := hasher.Hash(password)
	if err != nil {
		e.t.Fatalf("hash password: %v", err)
	}
	now := domain.Time(time.Now())
	u := domain.User{
		ID:           domain.UserID(app.RandomIDGen{}.NewID(app.PrefixUser)),
		Username:     username,
		PasswordHash: hash,
		Role:         role,
		Active:       true,
		RowVersion:   1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	ctx := context.Background()
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		if err := tx.Identities().CreateUser(ctx, u); err != nil {
			return err
		}
		for _, g := range groups {
			grp, err := tx.Identities().GroupByName(ctx, g)
			if err != nil {
				return fmt.Errorf("group %q: %w", g, err)
			}
			if err := tx.Identities().AddMember(ctx, grp.ID, u.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.t.Fatalf("seed user %s: %v", username, err)
	}
	return u.ID
}

// seedGroup 创建组并返回 ID。
func (e *env) seedGroup(name string) domain.GroupID {
	e.t.Helper()
	id := domain.GroupID(app.RandomIDGen{}.NewID(app.PrefixGroup))
	ctx := context.Background()
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Identities().CreateGroup(ctx, domain.Group{ID: id, Name: name, CreatedAt: domain.Time(time.Now())})
	}); err != nil {
		e.t.Fatalf("seed group %s: %v", name, err)
	}
	return id
}

// seedTag 创建标签并返回 ID。
func (e *env) seedTag(name string, typ domain.TagType) domain.TagID {
	e.t.Helper()
	id := domain.TagID(app.RandomIDGen{}.NewID(app.PrefixTag))
	ctx := context.Background()
	if err := e.rt.DB.WithTx(ctx, func(ctx context.Context, tx app.Tx) error {
		return tx.Tags().Create(ctx, domain.Tag{ID: id, Type: typ, Name: name, Canonical: name})
	}); err != nil {
		e.t.Fatalf("seed tag %s: %v", name, err)
	}
	return id
}

// waitForJob 轮询作业终态（上限约 10 秒）。
func (e *env) waitForJob(s *session, jobID string) domain.JobState {
	e.t.Helper()
	var last domain.JobState
	ok := waitUntil(func() bool {
		var view domain.JobView
		if r := s.GetJSON("/api/v1/admin/jobs/"+jobID, &view); r.Status == http.StatusOK {
			last = view.State
			return last == domain.JobSucceeded || last == domain.JobFailed || last == domain.JobCanceled
		}
		return false
	})
	if !ok {
		e.t.Fatalf("job %s did not finish, last state %q", jobID, last)
	}
	return last
}
