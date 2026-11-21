package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// downloadPackage 处理 GET /models/{id}/package：流式返回该版本源包。
//
// 为什么所有守卫都在用例层、handler 只负责映射：
//   - 一旦调用 WriteHeader 就不能再改成错误响应（半截 zip 比 500 更难排查），
//     所以"是否允许下载/包多大"必须由 OpenPackage 在返回流之前决定；
//   - 具体错误码集中在本文件（先例：errDuplicateVersion）：下载用例里的
//     ErrConflict 只有"源状态不可用"一种含义，ErrForbidden 只有"下载未开启"
//     （全局开关、根级开关、根停用）一种含义，在这里翻译成稳定码不会与其它用例
//     的 409/403 混淆。
//
// 已知代价（fix round 1 裁决：保持现状、不额外优化）：
//   - Go 1.22+ 的方法+路径路由里 "GET" 同时匹配 HEAD，因此 HEAD 请求也会触发
//     完整打包（大目录 = 数十秒 CPU + 一份临时磁盘），随后响应体被 net/http 丢弃。
//     这不影响安全，只影响资源占用；若要优化，应显式注册 HEAD 并返回 405。
//   - 并发下载不设全局临时磁盘配额：N 个并发就是 N 份临时 zip，
//     运维约束写进 runbook（Task 11），不在代码里加隐式限流。
func (s *server) downloadPackage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	if id == "" {
		// 空 ID 等价于"不存在的模型"，与用例层同形，不落到仓储层兜圈。
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	stream, err := s.svc.OpenPackage(r.Context(), *p, id)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConflict):
			s.fail(w, r, errSourceUnavailable)
		case errors.Is(err, domain.ErrForbidden):
			s.fail(w, r, errDownloadDisabled)
		default:
			s.fail(w, r, err)
		}
		return
	}
	// Close 同时删掉临时 zip：无论正常结束还是客户端中途断开都要走到。
	defer stream.Reader.Close()

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	// 用 PathEscape 而不是手写引号转义：它会把 `"`、CR、LF、`%` 全部转义，
	// 附件名无法借此注入额外响应头或打断 quoted-string。
	h.Set("Content-Disposition", `attachment; filename="`+url.PathEscape(stream.Name)+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Content-Length", strconv.FormatInt(stream.Size, 10))
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, stream.Reader); err != nil {
		// 响应头已经发出：这里只能记录，不能改状态码。
		s.cfg.Logf("httpapi: stream package %s: %v", r.URL.Path, err)
	}
}
