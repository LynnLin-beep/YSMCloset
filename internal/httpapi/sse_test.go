package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/httpapi"
)

// sseServer 用真实 HTTP 服务跑 SSE：并发下读响应体不会和 handler 写共享内存。
// done 在 handler 返回后关闭，用于断言「取消/撤权后订阅真的退出」。
type sseServer struct {
	*httptest.Server
	done chan struct{}
}

func newSSEServer(h http.Handler) *sseServer {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	return &sseServer{Server: srv, done: done}
}

func (s *sseServer) waitDone(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(within):
		t.Fatalf("SSE handler 在 %v 内没有退出", within)
	}
}

func sseRequest(t *testing.T, ctx context.Context, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.AddCookie(&http.Cookie{Name: "ysmcloset_session", Value: "s"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

// TestSSEStreamsEventsAndStopsOnCancel 覆盖任务要求的「SSE 在 ctx 取消后退出」。
func TestSSEStreamsEventsAndStopsOnCancel(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	events := make(chan app.JobEvent, 4)
	var gotJob domain.JobID
	var gotPrincipal domain.Principal
	svc.jobEventsFn = func(_ context.Context, p domain.Principal, id domain.JobID) (<-chan app.JobEvent, error) {
		gotJob, gotPrincipal = id, p
		return events, nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 30 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}

	events <- app.JobEvent{JobID: "j1", State: domain.JobRunning, Detail: "walking"}
	reader := bufio.NewReader(resp.Body)
	var payload string
	for i := 0; i < 10; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read event: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			payload = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			break
		}
	}
	var ev app.JobEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatalf("event payload not JSON: %q (%v)", payload, err)
	}
	if ev.State != domain.JobRunning || ev.JobID != "j1" {
		t.Fatalf("unexpected event: %+v", ev)
	}

	if gotJob != "j1" {
		t.Errorf("订阅的作业 = %q，应只订阅请求的那个作业（禁止全局广播）", gotJob)
	}
	if gotPrincipal.UserID != "u-admin" {
		t.Errorf("订阅主体 = %+v", gotPrincipal)
	}

	// 取消请求上下文后，handler 必须退出（退订并释放连接）。
	cancel()
	srv.waitDone(t, 3*time.Second)
}

// TestSSEReauthorizesBeforeSubscribe 断言订阅前重新授权：除认证中间件外，
// SSE 处理器必须再次调用 Principal。
func TestSSEReauthorizesBeforeSubscribe(t *testing.T) {
	svc := &fakeService{}
	var principalCalls int
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		principalCalls++
		p := testAdmin()
		return &p, nil
	}
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		return make(chan app.JobEvent), nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 20 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	cancel()
	srv.waitDone(t, 3*time.Second)
	if principalCalls < 2 {
		t.Fatalf("Principal 调用次数 = %d，SSE 订阅前必须重新授权", principalCalls)
	}
}

// TestSSEClosesOnPolicyEpochChange 断言策略代次变化后订阅被关闭（撤权立即生效）。
func TestSSEClosesOnPolicyEpochChange(t *testing.T) {
	svc := &fakeService{}
	var principalCalls int
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		principalCalls++
		p := testAdmin()
		if principalCalls > 2 {
			p.PolicyEpoch = 99
		}
		return &p, nil
	}
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		return make(chan app.JobEvent), nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 10 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	srv.waitDone(t, 3*time.Second)
}

// TestSSEClosesOnSessionInvalidation 断言会话失效（如登出或过期）后订阅被关闭。
func TestSSEClosesOnSessionInvalidation(t *testing.T) {
	svc := &fakeService{}
	var principalCalls int
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		principalCalls++
		if principalCalls > 2 {
			return nil, domain.ErrUnauthorized
		}
		p := testAdmin()
		return &p, nil
	}
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		return make(chan app.JobEvent), nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 10 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()
	srv.waitDone(t, 3*time.Second)
}

// TestSSEClosesOnRoleDemotion 断言管理员被降级为非管理员后订阅被关闭。
func TestSSEClosesOnRoleDemotion(t *testing.T) {
	svc := &fakeService{}
	var principalCalls int
	svc.principalFn = func(context.Context, string) (*domain.Principal, error) {
		principalCalls++
		p := testAdmin()
		if principalCalls > 2 {
			p.Role = domain.RoleViewer
		}
		return &p, nil
	}
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		return make(chan app.JobEvent), nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 10 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()
	srv.waitDone(t, 3*time.Second)
}

// TestSSEForbiddenBeforeStream 断言无权限时在开始流之前返回 JSON 403。
func TestSSEForbiddenBeforeStream(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(domain.Principal{UserID: "u1", Role: domain.RoleViewer, Active: true})
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		return nil, domain.ErrForbidden
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 20 * time.Millisecond})
	rec := serve(h, http.MethodGet, "/api/v1/admin/jobs/j1/events", "", sessionCookie("s"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q，未开始流时应返回 JSON", ct)
	}
}

// TestSSEChannelCloseEndsStream 断言用例层关闭通道后连接结束。
func TestSSEChannelCloseEndsStream(t *testing.T) {
	svc := &fakeService{}
	svc.principalFn = allowPrincipal(testAdmin())
	svc.jobEventsFn = func(context.Context, domain.Principal, domain.JobID) (<-chan app.JobEvent, error) {
		ch := make(chan app.JobEvent, 1)
		ch <- app.JobEvent{JobID: "j1", State: domain.JobSucceeded}
		close(ch)
		return ch, nil
	}
	h := httpapi.New(svc, httpapi.Config{SSEHeartbeat: 10 * time.Millisecond})
	srv := newSSEServer(h)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := sseRequest(t, ctx, srv.URL+"/api/v1/admin/jobs/j1/events")
	defer resp.Body.Close()
	srv.waitDone(t, 3*time.Second)
}
