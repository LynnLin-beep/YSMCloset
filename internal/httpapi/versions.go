package httpapi

import (
	"net/http"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// modelVersions 处理 GET /models/{id}/versions：同组内当前主体可见的版本列表。
//
// 为什么 handler 只做三件事（取主体、调用例、包 {items}）：
//   - 可见性判定在用例层（先 Detail 再 Versions），不可见与不存在同为 404，
//     不在这里预判，否则会多出第二个"这个版本存在吗"的真相；
//   - 排序口径（version_sort DESC）只在仓储一处，handler 重排会让两处口径分叉；
//   - isCurrent 由用例层按请求里的 modelID 标好，handler 不改写。
//
// 响应体是 {items: [...]} 而不是裸数组：组级元数据（标题、锁标记）后续可加，
// 包一层不用改客户端；空集合归一为 []（契约 required 数组不允许 null）。
func (s *server) modelVersions(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	id := domain.ModelID(r.PathValue("id"))
	if id == "" {
		// 空 ID 等价于"不存在的模型"：与用例层同形，避免落到仓储层再兜一圈。
		s.fail(w, r, domain.ErrNotFound)
		return
	}
	versions, err := s.svc.Versions(r.Context(), *p, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": nonNil(versions)})
}
