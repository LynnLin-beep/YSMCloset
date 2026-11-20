//go:build linux

package perf

import "syscall"

// diskSpaceGiB 返回磁盘总量与可用量（GiB）。
//
// 只有 Linux 有 Statfs 的稳定封装；其它平台走 disk_other.go 的零值实现，
// 这样 `GOOS=windows go build ./...`（交叉编译关卡）不会因为性能工具而失败。
func diskSpaceGiB(path string) (total, avail int64) {
	if path == "" {
		return 0, 0
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	return int64(st.Blocks) * int64(st.Bsize) / (1 << 30), int64(st.Bavail) * int64(st.Bsize) / (1 << 30)
}
