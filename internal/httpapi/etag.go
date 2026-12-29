package httpapi

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 强 ETag 前缀：不同资源族的版本号含义不同，用前缀防止跨族误用。
const (
	etagModel    = "m" // "m-<modelId>-<rowVersion>"
	etagRevision = "r" // "r-<revisionId>-<version>"
	etagPolicy   = "p" // "p-<tagId>-<version>"
)

// etagPattern 只接受强 ETag：必须带双引号，弱前缀 W/ 与裸值一律拒绝。
// 版本段限制 18 位十进制，避免溢出。
var etagPattern = regexp.MustCompile(`^"([a-z])-(.+)-([0-9]{1,18})"$`)

// formatETag 生成强 ETag。
func formatETag(prefix, id string, version int64) string {
	return fmt.Sprintf(`"%s-%s-%d"`, prefix, id, version)
}

// parseIfMatch 解析并校验 If-Match 强 ETag，返回其中绑定的版本号。
// 缺失、格式错误、前缀或 ID 不匹配都返回 domain.ErrPreconditionFailed（对外 412）：
// 绝不允许「解析失败就当没传」而静默覆盖并发写入。
func parseIfMatch(header, prefix, id string) (int64, error) {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return 0, domain.ErrPreconditionFailed
	}
	m := etagPattern.FindStringSubmatch(raw)
	if m == nil {
		return 0, domain.ErrPreconditionFailed
	}
	if m[1] != prefix || m[2] != id {
		return 0, domain.ErrPreconditionFailed
	}
	version, err := strconv.ParseInt(m[3], 10, 64)
	if err != nil || version < 0 {
		return 0, domain.ErrPreconditionFailed
	}
	// 只接受**我们自己签发的**那个字面串：`"m-mdl-1-007"` 数值上等于 7，但它不是本服务
	// 发出的 ETag。强 ETag 的语义是按字节比较，宽容的"数值相同就算匹配"会让
	// "客户端必须原样回传"这条纪律变成"随便拼个能对上数字的串就行"——一旦将来有人
	// 在 ETag 里编入别的信息（分片、变体），这种宽容就会静默放行错误的前置条件。
	if strconv.FormatInt(version, 10) != m[3] {
		return 0, domain.ErrPreconditionFailed
	}
	return version, nil
}
