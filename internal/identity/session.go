package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
)

const (
	// sessionTokenBytes 是令牌的熵（32 字节 = 256 bit）。
	sessionTokenBytes = 32
)

// SessionIssuer 是 app.SessionIssuer 的 crypto/rand 实现。
//
// 令牌形态：32 字节随机数的 base64url 无填充编码（43 字符）。
// 持久化侧只保存 sha256(明文令牌)；明文只出现在 Set-Cookie 与本次请求中，
// 因此数据库泄露不等于会话可被冒用（设计稿 §4.2）。
type SessionIssuer struct {
	// rand 只用于取熵；测试可替换为确定性源。
	rand io.Reader
}

var _ app.SessionIssuer = (*SessionIssuer)(nil)

// NewSessionIssuer 返回使用 crypto/rand 的会话令牌签发器。
func NewSessionIssuer() app.SessionIssuer {
	return &SessionIssuer{rand: rand.Reader}
}

// Issue 生成新令牌，返回明文与持久化用摘要。
func (s *SessionIssuer) Issue() (string, []byte, error) {
	if s.rand == nil {
		return "", nil, errors.New("identity: session issuer without entropy source")
	}

	buf := make([]byte, sessionTokenBytes)
	if _, err := io.ReadFull(s.rand, buf); err != nil {
		return "", nil, fmt.Errorf("identity: read session token entropy: %w", err)
	}

	token := base64.RawURLEncoding.EncodeToString(buf)
	return token, s.Digest(token), nil
}

// Digest 返回令牌的 sha256 摘要（32 字节），用于 sessions.token_hash 查表。
// 对任意令牌都是确定性函数，包括从未签发过的令牌。
func (s *SessionIssuer) Digest(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	digest := make([]byte, sha256.Size)
	copy(digest, sum[:])
	return digest
}
