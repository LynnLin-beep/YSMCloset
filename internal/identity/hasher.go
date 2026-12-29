// Package identity 实现密码哈希、会话令牌与登录用例。
//
// 约束（设计稿 §4.2）：
//   - 密码只以 Argon2id PHC 字符串形式存储，明文密码永不出本包。
//   - 会话令牌只以 sha256 摘要形式持久化；明文只经 HttpOnly Cookie 下发。
//   - 登录失败不区分「用户不存在／口令错误／账户禁用」，统一返回
//     domain.ErrUnauthorized，且无论用户是否存在都执行一次完整 Argon2id 计算，
//     避免通过响应或耗时枚举用户。
package identity

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/LynnLin-beep/YSMCloset/internal/app"
)

// Argon2id 参数（计划 T4：t=3, m=64 MiB, p=2, salt=16B, key=32B）。
const (
	argonTime    uint32 = 3
	argonMemory  uint32 = 64 * 1024 // 64 MiB, 以 KiB 计
	argonThreads uint8  = 2
	argonSaltLen int    = 16
	argonKeyLen  uint32 = 32

	argonVersion = 19
	// argonAlgorithm 是 PHC 字符串中的算法标识。
	argonAlgorithm = "argon2id"

	// 解析校验上限：数据库里的哈希行若被篡改，不能让它驱动无界的
	// 内存/CPU 消耗（登录是最廉价的未认证入口）。
	maxArgonMemory  = 256 * 1024 // 256 MiB
	maxArgonTime    = 16
	maxArgonThreads = 16
	minSaltLen      = 8
	minKeyLen       = 16
)

// ErrMalformedHash 表示持久化的口令哈希不是可解析的 Argon2id PHC 字符串。
var ErrMalformedHash = errors.New("identity: malformed argon2id hash")

// Hasher 是 app.PasswordHasher 的 Argon2id 实现。
//
// 零值不可用；请用 NewHasher 构造。结构体字段全部不可变，可安全并发使用。
type Hasher struct {
	time    uint32
	memory  uint32
	threads uint8
	saltLen int
	keyLen  uint32
	// rand 只用于取盐；测试可替换为确定性源。
	rand io.Reader
}

// 编译期断言。
var _ app.PasswordHasher = (*Hasher)(nil)

// NewHasher 返回使用固定校准参数（t=3, m=64 MiB, p=2）的 Argon2id 哈希器。
func NewHasher() app.PasswordHasher {
	return &Hasher{
		time:    argonTime,
		memory:  argonMemory,
		threads: argonThreads,
		saltLen: argonSaltLen,
		keyLen:  argonKeyLen,
		rand:    rand.Reader,
	}
}

// Hash 计算密码的 Argon2id PHC 字符串（每次都使用新的 16 字节随机盐）。
func (h *Hasher) Hash(password string) (string, error) {
	if h.rand == nil {
		return "", errors.New("identity: hasher without entropy source")
	}

	salt := make([]byte, h.saltLen)
	if _, err := io.ReadFull(h.rand, salt); err != nil {
		return "", fmt.Errorf("identity: read salt: %w", err)
	}

	key := argon2.IDKey([]byte(password), salt, h.time, h.memory, h.threads, h.keyLen)

	var b strings.Builder
	b.Grow(96)
	b.WriteString("$")
	b.WriteString(argonAlgorithm)
	b.WriteString("$v=")
	b.WriteString(strconv.Itoa(argonVersion))
	b.WriteString("$m=")
	b.WriteString(strconv.FormatUint(uint64(h.memory), 10))
	b.WriteString(",t=")
	b.WriteString(strconv.FormatUint(uint64(h.time), 10))
	b.WriteString(",p=")
	b.WriteString(strconv.FormatUint(uint64(h.threads), 10))
	b.WriteString("$")
	b.WriteString(base64.RawStdEncoding.EncodeToString(salt))
	b.WriteString("$")
	b.WriteString(base64.RawStdEncoding.EncodeToString(key))
	return b.String(), nil
}

// Verify 校验 password 是否匹配 PHC 哈希。
//
// 语义：
//   - 口令不匹配返回 (false, nil)。
//   - 哈希不可解析返回 (false, ErrMalformedHash)。
//   - 无论匹配与否都执行完整的 Argon2id 计算并用常量时间比较键，
//     因此耗时与匹配结果无关（防用户枚举，计划 T4 要求）。
func (h *Hasher) Verify(hash, password string) (bool, error) {
	params, err := parsePHC(hash)
	if err != nil {
		return false, err
	}

	key := argon2.IDKey([]byte(password), params.salt, params.time, params.memory, params.threads, uint32(len(params.key)))
	return subtle.ConstantTimeCompare(key, params.key) == 1, nil
}

// phcParams 是一次解析结果；参数取自持久化哈希，故必须校验上界。
type phcParams struct {
	time    uint32
	memory  uint32
	threads uint8
	salt    []byte
	key     []byte
}

// parsePHC 严格解析 `$argon2id$v=19$m=..,t=..,p=..$<salt>$<key>`。
func parsePHC(hash string) (phcParams, error) {
	var p phcParams

	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		return p, fmt.Errorf("%w: want 6 fields, got %d", ErrMalformedHash, len(parts))
	}
	if parts[0] != "" {
		return p, fmt.Errorf("%w: missing leading $", ErrMalformedHash)
	}
	if parts[1] != argonAlgorithm {
		return p, fmt.Errorf("%w: algorithm %q, want %q", ErrMalformedHash, parts[1], argonAlgorithm)
	}
	if parts[2] != "v="+strconv.Itoa(argonVersion) {
		return p, fmt.Errorf("%w: version %q, want v=%d", ErrMalformedHash, parts[2], argonVersion)
	}
	if err := parseParams(parts[3], &p); err != nil {
		return p, err
	}

	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil {
		return p, fmt.Errorf("%w: salt is not unpadded base64: %v", ErrMalformedHash, err)
	}
	if len(salt) < minSaltLen {
		return p, fmt.Errorf("%w: salt length %d < %d", ErrMalformedHash, len(salt), minSaltLen)
	}

	key, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil {
		return p, fmt.Errorf("%w: key is not unpadded base64: %v", ErrMalformedHash, err)
	}
	if len(key) < minKeyLen {
		return p, fmt.Errorf("%w: key length %d < %d", ErrMalformedHash, len(key), minKeyLen)
	}

	p.salt, p.key = salt, key
	return p, nil
}

// parseParams 解析 `m=<KiB>,t=<iters>,p=<threads>`，字段顺序不限但三项必须齐全。
func parseParams(field string, p *phcParams) error {
	var haveM, haveT, haveP bool

	for _, kv := range strings.Split(field, ",") {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("%w: param %q is not key=value", ErrMalformedHash, kv)
		}
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return fmt.Errorf("%w: param %q: %v", ErrMalformedHash, kv, err)
		}

		switch name {
		case "m":
			if n == 0 || n > maxArgonMemory {
				return fmt.Errorf("%w: memory %d outside (0, %d]", ErrMalformedHash, n, maxArgonMemory)
			}
			p.memory, haveM = uint32(n), true
		case "t":
			if n == 0 || n > maxArgonTime {
				return fmt.Errorf("%w: time %d outside (0, %d]", ErrMalformedHash, n, maxArgonTime)
			}
			p.time, haveT = uint32(n), true
		case "p":
			if n == 0 || n > maxArgonThreads {
				return fmt.Errorf("%w: threads %d outside (0, %d]", ErrMalformedHash, n, maxArgonThreads)
			}
			p.threads, haveP = uint8(n), true
		default:
			return fmt.Errorf("%w: unknown param %q", ErrMalformedHash, name)
		}
	}

	if !haveM || !haveT || !haveP {
		return fmt.Errorf("%w: params need m, t and p", ErrMalformedHash)
	}
	return nil
}
