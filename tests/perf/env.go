package perf

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

// 机器规格：设计稿 §10 的目标是「SSD / 4 vCPU / 8 GiB」，但验收报告的基准是
// **实测机器**。把真实规格采下来写进报告，否则数字无法被判断含义（也容易变成
// 「假装跑在 4 vCPU 上」）。
type MachineSpec struct {
	CPUs         int    `json:"cpus"`
	CPUModel     string `json:"cpuModel"`
	MemTotalKiB  int64  `json:"memTotalKiB"`
	MemAvailKiB  int64  `json:"memAvailKiB"`
	DiskTotalGiB int64  `json:"diskTotalGiB"`
	DiskAvailGiB int64  `json:"diskAvailGiB"`
	DiskFSType   string `json:"diskFSType"`
	DiskDevice   string `json:"diskDevice"`
	GoVersion    string `json:"goVersion"`
	GoMaxProcs   int    `json:"gomaxprocs"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	MariaDBVer   string `json:"mariadbVersion"`
	// CgroupCPUQuota 是容器 CPU 配额（nproc 会被配额限制，与物理核数不同）。
	CgroupCPUQuota int `json:"cgroupCpuQuota,omitempty"`
}

// ProbeMachine 采集本机规格。path 用于判断磁盘类型（填仓库或数据目录）。
func ProbeMachine(ctx context.Context, dsn, path string) MachineSpec {
	spec := MachineSpec{
		CPUs:       runtime.NumCPU(),
		GoVersion:  runtime.Version(),
		GoMaxProcs: runtime.GOMAXPROCS(0),
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		MariaDBVer: mariadbVersion(ctx, dsn),
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				spec.CPUModel = strings.TrimSpace(v)
				break
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			n, _ := strconv.ParseInt(fields[1], 10, 64)
			switch fields[0] {
			case "MemTotal:":
				spec.MemTotalKiB = n
			case "MemAvailable:":
				spec.MemAvailKiB = n
			}
		}
	}
	spec.CgroupCPUQuota = cgroupCPUQuota()
	spec.DiskTotalGiB, spec.DiskAvailGiB = diskSpaceGiB(path)
	spec.DiskFSType, spec.DiskDevice = diskType(path)
	return spec
}

// cgroupCPUQuota 返回容器 CPU 配额（cgroup v2 的 cpu.max，v1 的 cfs_quota/cfs_period）。
// 没有配额时返回 0。这解释了「cpuinfo 有 N 核、nproc 却只有 2」的常见差异。
func cgroupCPUQuota() int {
	if b, err := os.ReadFile("/sys/fs/cgroup/cpu.max"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) == 2 && fields[0] != "max" {
			q, e1 := strconv.Atoi(fields[0])
			p, e2 := strconv.Atoi(fields[1])
			if e1 == nil && e2 == nil && p > 0 {
				quota := q / p
				if quota > 0 {
					return quota
				}
				return 1
			}
		}
	}
	q, err1 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_quota_us")
	p, err2 := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_period_us")
	if err1 == nil && err2 == nil {
		qv, e1 := strconv.Atoi(strings.TrimSpace(string(q)))
		pv, e2 := strconv.Atoi(strings.TrimSpace(string(p)))
		if e1 == nil && e2 == nil && qv > 0 && pv > 0 {
			return qv / pv
		}
	}
	return 0
}

// diskType 尽力给出文件系统与底层设备（overlay 挂载下只能拿到虚拟设备，如实写下来）。
func diskType(path string) (fstype, device string) {
	if path == "" {
		return "", ""
	}
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", ""
	}
	best := ""
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mnt, fs, dev := fields[1], fields[2], fields[0]
		if mnt == "/" {
			continue
		}
		if strings.HasPrefix(path, mnt) && len(mnt) > len(best) {
			best, fstype, device = mnt, fs, dev
		}
	}
	if best == "" {
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[1] == "/" {
				return fields[2], fields[0]
			}
		}
	}
	return fstype, device
}

func mariadbVersion(ctx context.Context, dsn string) string {
	if dsn == "" {
		return ""
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return ""
	}
	defer db.Close()
	var v string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&v); err != nil {
		return ""
	}
	return v
}

// ServerSettings 读几条影响结论的 MariaDB 变量（缓冲池、慢日志、只读等），
// 报告里必须写明：同一个 SQL 在 innodb_buffer_pool_size 不同时能差一个数量级。
func ServerSettings(ctx context.Context, dsn string) (map[string]string, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	want := []string{
		"innodb_buffer_pool_size", "innodb_flush_log_at_trx_commit", "version",
		"character_set_server", "collation_server", "long_query_time", "tmp_table_size",
		"max_heap_table_size", "innodb_io_capacity",
	}
	out := map[string]string{}
	for _, name := range want {
		var v string
		err := db.QueryRowContext(ctx, "SELECT @@GLOBAL."+name).Scan(&v)
		if err != nil {
			continue
		}
		if name == "innodb_buffer_pool_size" || name == "tmp_table_size" || name == "max_heap_table_size" {
			if n, convErr := strconv.ParseInt(v, 10, 64); convErr == nil {
				v = fmt.Sprintf("%d (%d MiB)", n, n/(1<<20))
			}
		}
		out[name] = v
	}
	return out, nil
}
