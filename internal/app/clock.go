package app

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
	"time"
)

// SystemClock 是生产环境时钟。测试必须注入固定时钟，不得直接读 time.Now。
type SystemClock struct{}

// Now 返回当前 UTC 时间，精度截断到微秒以与数据库存储一致。
func (SystemClock) Now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// RandomIDGen 生成不透明 ID：前缀 + 16 字节 crypto/rand（base32 小写无填充）。
type RandomIDGen struct{}

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewID 生成形如 `mdl_4f2k...` 的 ID。前缀只用于可读性，不是类型信息。
func (RandomIDGen) NewID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败意味着系统熵源不可用；此处不可降级到可预测随机数。
		panic("ysmcloset: crypto/rand unavailable: " + err.Error())
	}
	enc := strings.ToLower(idEncoding.EncodeToString(b[:]))
	if prefix == "" {
		return enc
	}
	return prefix + "_" + enc
}

// 语义前缀（仅用于日志可读性，不参与授权判断）。
const (
	PrefixModel    = "mdl"
	PrefixRevision = "rev"
	PrefixTag      = "tag"
	PrefixUser     = "usr"
	PrefixGroup    = "grp"
	PrefixRoot     = "root"
	PrefixSource   = "src"
	PrefixJob      = "job"
	PrefixArtifact = "art"
	PrefixAudit    = "aud"
)
