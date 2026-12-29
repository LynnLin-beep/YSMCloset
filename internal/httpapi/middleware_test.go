package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// testConfig 返回填好默认值的配置，供中间件单测使用。
func testConfig() Config { return Config{}.withDefaults() }

func TestSecurityHeaders(t *testing.T) {
	h := securityHeaders(testConfig())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/models", nil))

	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "private, no-store")
	}
	if v := rec.Header().Get("X-Content-Type-Options"); v != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", v)
	}
	if v := rec.Header().Get("X-Frame-Options"); v != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", v)
	}
	if v := rec.Header().Get("Referrer-Policy"); v == "" {
		t.Error("Referrer-Policy 缺失")
	}
	if v := rec.Header().Get("Content-Security-Policy"); v != "" {
		t.Errorf("JSON 响应不应带 CSP，得到 %q", v)
	}
}

// TestCSPOnHTMLResponses 断言只有 HTML 响应带收紧的 CSP（同源脚本、不加载远程资源）。
func TestCSPOnHTMLResponses(t *testing.T) {
	h := securityHeaders(testConfig())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<html></html>"))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("HTML 响应必须带 Content-Security-Policy")
	}
	for _, must := range []string{"default-src", "script-src 'self'", "object-src 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, must) {
			t.Errorf("CSP 缺少 %q: %s", must, csp)
		}
	}
}

// TestCSPDoesNotAllowRemoteSources 断言 CSP 不放行任意外部来源（模型声明的远程 URL 必须加载不了）。
func TestCSPDoesNotAllowRemoteSources(t *testing.T) {
	csp := DefaultCSP
	if strings.Contains(csp, "http:") || strings.Contains(csp, "https:") || strings.Contains(csp, "*") {
		t.Fatalf("CSP 放行了通配/远程来源: %s", csp)
	}
}

func TestRecoverDoesNotLeakStack(t *testing.T) {
	h := requestID(recoverMiddleware(testConfig())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(errors.New("boom at /data/private/path.go:42"))
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/models", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "boom") || strings.Contains(raw, "goroutine") || strings.Contains(raw, ".go:") {
		t.Fatalf("panic 细节泄漏: %s", raw)
	}
	var body struct {
		Code      string `json:"code"`
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if body.Code != "INTERNAL" || body.RequestID == "" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestPanicAfterPartialWriteKeepsStatus(t *testing.T) {
	// 已经写过响应头时不能再改状态码；关键是连接不崩、不泄漏栈。
	h := requestID(recoverMiddleware(testConfig())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("late panic")
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（头已发出）", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "late panic") {
		t.Fatalf("panic 内容泄漏: %s", rec.Body.String())
	}
}

func TestRequestIDIsGeneratedAndPropagated(t *testing.T) {
	var seen string
	h := requestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = requestIDFrom(r.Context())
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/models", nil))

	if seen == "" {
		t.Fatal("context 中没有 requestId")
	}
	if got := rec.Header().Get("X-Request-Id"); got != seen {
		t.Fatalf("header=%q ctx=%q", got, seen)
	}
	// 客户端提供的 requestId 不被信任（防止日志注入/关联伪造）。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/models", nil)
	req2.Header.Set("X-Request-Id", "client-controlled")
	h.ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("X-Request-Id"); got == "client-controlled" {
		t.Fatal("不应接受客户端提供的 requestId")
	}
}

func TestParseIfMatch(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		prefix  string
		id      string
		want    int64
		wantErr bool
	}{
		{name: "合法模型 ETag", header: `"m-m1-7"`, prefix: etagModel, id: "m1", want: 7},
		{name: "合法版本 ETag", header: `"r-r9-12"`, prefix: etagRevision, id: "r9", want: 12},
		{name: "缺 If-Match", header: "", prefix: etagModel, id: "m1", wantErr: true},
		{name: "弱 ETag", header: `W/"m-m1-7"`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "无引号", header: `m-m1-7`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "前缀不符", header: `"r-m1-7"`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "ID 不符", header: `"m-other-7"`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "版本非数字", header: `"m-m1-abc"`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "多个 ETag", header: `"m-m1-7", "m-m1-8"`, prefix: etagModel, id: "m1", wantErr: true},
		{name: "版本溢出", header: `"m-m1-99999999999999999999"`, prefix: etagModel, id: "m1", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseIfMatch(tc.header, tc.prefix, tc.id)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %d", got)
				}
				if !errors.Is(err, domain.ErrPreconditionFailed) {
					t.Fatalf("err = %v, want ErrPreconditionFailed", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("version = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFormatETag(t *testing.T) {
	if got := formatETag(etagModel, "m-42", 9); got != `"m-m-42-9"` {
		t.Fatalf("etag = %q", got)
	}
}

func TestRateLimiterPerKey(t *testing.T) {
	lim := newRateLimiter(1, 1, testConfig().Now)
	if !lim.allow("a") {
		t.Fatal("首个请求应放行")
	}
	if lim.allow("a") {
		t.Fatal("同 key 第二次应被限速")
	}
	if !lim.allow("b") {
		t.Fatal("不同 key 不应互相影响")
	}
}

// TestRateLimiterBoundedBuckets 钉住桶数量的**硬**上限。
//
// 键由调用方决定（用户名、远端地址都可能是攻击者选的），所以 map 不能只靠"清掉已回满的桶"
// 来收敛：桶都很新时一个也清不掉，旧实现会继续插入、无界增长。现在满了就拒绝新键
// （fail-closed）——内存有上界，而且这条路走不到正常用户：能填满 4096 个键的登录尝试
// 必然先被"按来源"的那一层挡住。
func TestRateLimiterBoundedBuckets(t *testing.T) {
	// 速率极低 ⇒ 桶永远回不满 ⇒ evictLocked 清不掉任何东西。
	lim := newRateLimiter(0.0001, 100, testConfig().Now)
	for i := 0; i < 4096; i++ {
		if !lim.allow("key-" + strconv.Itoa(i)) {
			t.Fatalf("第 %d 个新键应放行（还没到上限）", i)
		}
	}
	if lim.allow("one-more") {
		t.Fatal("达到上限后必须拒绝新键（否则键由调用方决定 ⇒ 内存无界）")
	}
	if got := len(lim.buckets); got != 4096 {
		t.Fatalf("buckets=%d want 4096", got)
	}
	// 已有键仍照常可用：拒绝新键只影响"新键"，不该把现有客户端一起挡死。
	if !lim.allow("key-0") {
		t.Fatal("已有键应继续放行（它还有 99 个令牌）")
	}
}
