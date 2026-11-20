//go:build !linux

package perf

// diskSpaceGiB 在非 Linux 平台上返回零值。
//
// 性能基线只在我的 Linux 开发机/CI 上跑；这里存在的意义是让整个仓库能交叉编译。
func diskSpaceGiB(path string) (total, avail int64) { return 0, 0 }
