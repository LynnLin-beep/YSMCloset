package httpapi

import (
	"net/http"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// filenameSyncBody 是 POST /admin/roots/{id}/filename-sync 的请求体。
type filenameSyncBody struct {
	// Apply 为 false（默认）时是预演：只报告，不改文件也不改库。
	Apply bool `json:"apply"`
}

// filenameSync 处理 POST /admin/roots/{id}/filename-sync：执行一次文件名 ↔ 标签同步。
//
// 同步是**破坏性**的（会重命名源文件），因此：
//   - 只有管理员可用（用例层判定）；
//   - 默认预演，必须显式 apply=true 才动文件；
//   - 返回逐条报告（含跳过原因），不做静默。
func (s *server) filenameSync(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	rootID := domain.RootID(r.PathValue("id"))
	if rootID == "" {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	var body filenameSyncBody
	if err := s.decodeBody(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	report, err := s.svc.SyncFilenames(r.Context(), *p, rootID, body.Apply)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if report == nil {
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, report)
}
