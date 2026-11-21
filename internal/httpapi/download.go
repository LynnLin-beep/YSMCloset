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
//     ErrConflict 只有"源不可用"一种含义，ErrForbidden 只有"下载未开启"一种含义，
//     在这里翻译成稳定码不会与其它用例的 409/403 混淆。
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
