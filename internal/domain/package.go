package domain

import "io"

// PackageStream 是待发送的原包（单文件直传，或目录现场打包出的临时 zip）。
//
// 生命周期契约：Reader.Close 是释放资源的唯一出口——临时 zip 的 Close 会连同
// 删除临时文件一起完成（见 app.packageTempFile），因此调用方必须在写完响应后
// defer Close。把"删文件"藏进 Close 而不是让 handler 各自 defer os.Remove，
// 是因为失败路径（大小复查、审计失败、连接中断）都必须走到同一个清理点。
type PackageStream struct {
	// Reader 是包内容；调用方负责关闭。
	Reader io.ReadCloser
	// Name 是建议的附件名（不含任何目录部分）。
	Name string
	// Size 是 Reader 的精确字节数，用于 Content-Length。
	//
	// 必须在返回流之前算好：一旦写了响应头就不能再改成错误响应，
	// 所以所有守卫与规模判定都排在"返回流"之前。
	Size int64
}
