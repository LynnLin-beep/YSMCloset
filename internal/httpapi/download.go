package httpapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// msgPackageTooLarge 是**下载端**的 413 文案：这里超限的是"要产出的包"，
// 不是"客户端发来的请求体"（后者由 classify 的 msgPayloadTooLarge 覆盖）。
//
// 为什么值得一条独立文案：两种 413 的处置完全不同——请求体过大要分页或缩小请求，
// 包过大要换版本/联系管理员调整 YSMCLOSET_PACKAGE_MAX_BYTES，用同一句"request body too large"
// 会把人引到错误的方向。状态码与稳定码仍与 413 / PAYLOAD_TOO_LARGE 保持一致。
const msgPackageTooLarge = "package exceeds the configured size limit"

// msgPackageTooManyEntries 是"条目数超过上限"的专用文案。
//
// 与 msgPackageTooLarge 一样是 413 / PAYLOAD_TOO_LARGE，但处置不同：字节上限可以调
// YSMCLOSET_PACKAGE_MAX_BYTES 解决，条目数上限（资源保护）只能拆分来源或改常量——
// 复用 size limit 文案会把运维引到调字节上限上。
const msgPackageTooManyEntries = "package has too many entries"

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
// 已知代价：
//   - 并发下载不设全局临时磁盘配额：N 个并发就是 N 份临时 zip，
//     运维约束写进 runbook（Task 11），不在代码里加隐式限流。
//
// HEAD 显式拒绝（405，Allow: GET）。为什么不再"放行但不写审计"：
// Go 1.22+ 里 "GET" 模式同时匹配 HEAD，于是 HEAD 会完整打包（大目录 = 数十秒 CPU +
// 一份临时 zip），随后响应体被 net/http 丢弃；而它**不写** model.package_download
// 审计。两者合起来是"零痕迹地反复消耗 CPU/临时盘"，事后无法追责。
// 本路由的语义是"取走一个 zip"，探活没有意义（openapi 也只声明 GET）。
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
	if r.Method == http.MethodHead {
		// 见文件头"HEAD 显式拒绝"：打包不是幂等轻操作，用它探活等于免费消耗资源。
		w.Header().Set("Allow", http.MethodGet)
		s.methodNotAllowed(w, r)
		return
	}
	ctx := r.Context()
	stream, err := s.svc.OpenPackage(ctx, *p, id)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrConflict):
			s.fail(w, r, errSourceUnavailable)
		case errors.Is(err, domain.ErrForbidden):
			s.fail(w, r, errDownloadDisabled)
		case errors.Is(err, app.ErrPackageTooManyEntries):
			s.failPackageTooManyEntries(w, r)
		case errors.Is(err, domain.ErrPayloadTooLarge):
			s.failPackageTooLarge(w, r)
		default:
			s.fail(w, r, err)
		}
		return
	}
	// Close 同时删掉临时 zip：无论正常结束还是客户端中途断开都要走到。
	defer stream.Reader.Close()

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", contentDisposition(stream.Name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Content-Length", strconv.FormatInt(stream.Size, 10))
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, stream.Reader); err != nil {
		// 响应头已经发出：这里只能记录，不能改状态码。
		s.cfg.Logf("httpapi: stream package %s: %v", r.URL.Path, err)
	}
}

// failPackageTooLarge 用下载专用文案写 413（码与状态码与通用 413 一致）。
func (s *server) failPackageTooLarge(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{
		Code:      codePayloadTooLarge,
		Message:   msgPackageTooLarge,
		RequestID: requestIDFrom(r.Context()),
	})
}

// contentDisposition 生成 RFC 6266 的附件头：
//
//	attachment; filename="<ascii fallback>"; filename*=UTF-8''<pct-encoded>
//
// 为什么两个都给：中文模型名是主场景，只给 filename 时浏览器/curl -OJ 会把
// `%E4%B8%AD…` 当文件名（或者直接丢掉非 ASCII 字符）；而旧客户端只认 filename，
// 所以 ASCII 兜底也必须有。filename 里只保留可打印 ASCII，其余替换成 '_'，
// 因此该值永远无法打断 quoted-string（也不存在 CR/LF/引号注入）。
func contentDisposition(name string) string {
	return `attachment; filename="` + asciiFallbackName(name) + `"; filename*=UTF-8''` + encodeRFC5987(name)
}

// asciiFallbackName 生成只含可打印 ASCII 的兜底文件名（空则回落 "package"）。
func asciiFallbackName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 0x20 && r < 0x7f && r != '"' && r != '\\' && r != '/':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "package"
	}
	return out
}

// encodeRFC5987 按 RFC 5987 的 attr-char 集合做百分号编码（UTF-8 字节）。
func encodeRFC5987(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case strings.IndexByte("!#$&+-.^_`|~", c) >= 0:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}

// failPackageTooManyEntries 用"条目数超限"文案写 413（码与状态码与通用 413 一致）。
func (s *server) failPackageTooManyEntries(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusRequestEntityTooLarge, errorBody{
		Code:      codePayloadTooLarge,
		Message:   msgPackageTooManyEntries,
		RequestID: requestIDFrom(r.Context()),
	})
}
