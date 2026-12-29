package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// sseContentType 是 SSE 的媒体类型。
const sseContentType = "text/event-stream"

// jobEvents 处理 GET /admin/jobs/{id}/events。
//
// 安全约束（设计稿 §4.2 / §7.2）：
//   - 订阅前重新授权，且主体只来自 Cookie（不接受查询参数里的身份）；
//   - 只订阅该作业，事件流由用例层按模型可见性裁剪，禁止全局广播；
//   - 心跳时重新校验会话与策略代次，撤销或代次变化立即关流；
//   - 请求上下文取消（客户端断开/超时）即退订并返回。
func (s *server) jobEvents(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.principal(w, r); !ok {
		return
	}
	id := domain.JobID(r.PathValue("id"))
	if id == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}

	// 订阅前重新授权：不信任中间件缓存的主体，重新用 Cookie 换一次。
	token := sessionToken(r, s.cfg.CookieName)
	if token == "" {
		s.fail(w, r, domain.ErrUnauthorized)
		return
	}
	fresh, err := s.svc.Principal(r.Context(), token)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if fresh == nil || !fresh.Active {
		s.fail(w, r, domain.ErrUnauthorized)
		return
	}

	events, err := s.svc.JobEvents(r.Context(), *fresh, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if events == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}

	// 从这里开始是流：头一旦发出就只能靠关流表达失败，因此上面全部校验先行完成。
	w.Header().Set("Content-Type", sseContentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // 反代不要缓冲事件
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", defaultRetryHint); err != nil {
		return
	}
	flush(w)

	ctx := r.Context()
	ticker := time.NewTicker(s.cfg.SSEHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-events:
			if !open {
				return
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			flush(w)
		case <-ticker.C:
			if !s.sseStillAuthorized(ctx, token, fresh) {
				return
			}
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flush(w)
		}
	}
}

// sseStillAuthorized 重新校验会话有效性、账户启用状态、管理员角色与策略代次。
//
// 必须走 Principal(ctx, token) 而不是 Account(ctx, *p)：Account 只查用户表与全局配置，
// 不校验会话是否已被登出/过期，也不校验角色是否被降级。
func (s *server) sseStillAuthorized(ctx context.Context, token string, p *domain.Principal) bool {
	cur, err := s.svc.Principal(ctx, token)
	if err != nil || cur == nil {
		return false
	}
	if !cur.Active || !cur.IsAdmin() {
		return false
	}
	return cur.PolicyEpoch == p.PolicyEpoch
}

// writeSSEEvent 写一条 SSE 事件。
func writeSSEEvent(w io.Writer, ev app.JobEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: job\ndata: %s\n\n", payload)
	return err
}

// flush 把已写内容推给客户端。
func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
