package perf

import (
	"sort"
	"time"
)

// 统计：性能基线报告里的每个数字都必须来自这里，而不是"看起来还行"。
//
// 取 p50/p95/p99 用 nearest-rank（对 100 个样本，p95 = 第 95 个），
// 与运维看延迟分位数的习惯一致；样本不足时返回实测最大值并标注 N。

// Summary 是一组样本的延迟统计。
type Summary struct {
	Case   string        `json:"case"`
	N      int           `json:"n"`
	Errors int           `json:"errors"`
	P50    time.Duration `json:"-"`
	P95    time.Duration `json:"-"`
	P99    time.Duration `json:"-"`
	Mean   time.Duration `json:"-"`
	Max    time.Duration `json:"-"`
	Min    time.Duration `json:"-"`
	// QPS 是这一组样本的吞吐（= 样本数 / 墙钟时间），并发越高才有意义。
	QPS float64 `json:"qps"`
	// Wall 是采样墙钟时间。
	Wall time.Duration `json:"-"`

	P50ms  float64 `json:"p50_ms"`
	P95ms  float64 `json:"p95_ms"`
	P99ms  float64 `json:"p99_ms"`
	MeanMS float64 `json:"mean_ms"`
	MaxMS  float64 `json:"max_ms"`
	MinMS  float64 `json:"min_ms"`
	WallMS float64 `json:"wall_ms"`

	// Target 是验收上限（0 表示该用例没有阈值）。
	Target   time.Duration `json:"-"`
	TargetMS float64       `json:"target_ms"`
	Pass     bool          `json:"pass"`
	Eligible bool          `json:"eligible"` // 是否参与「是否达标」判定
}

// Summarize 汇总一组延迟样本。durations 不必有序；wall 是采集这组样本的总耗时。
func Summarize(name string, durations []time.Duration, errors int, wall time.Duration, target time.Duration) Summary {
	s := Summary{Case: name, N: len(durations), Errors: errors, Wall: wall, Target: target}
	s.Eligible = target > 0
	if len(durations) == 0 {
		s.Pass = !s.Eligible
		return s
	}
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var total time.Duration
	for _, d := range sorted {
		total += d
	}
	s.Min = sorted[0]
	s.Max = sorted[len(sorted)-1]
	s.Mean = total / time.Duration(len(sorted))
	s.P50 = percentile(sorted, 50)
	s.P95 = percentile(sorted, 95)
	s.P99 = percentile(sorted, 99)
	if wall > 0 {
		s.QPS = float64(len(sorted)) / wall.Seconds()
	}

	s.P50ms = ms(s.P50)
	s.P95ms = ms(s.P95)
	s.P99ms = ms(s.P99)
	s.MeanMS = ms(s.Mean)
	s.MaxMS = ms(s.Max)
	s.MinMS = ms(s.Min)
	s.WallMS = ms(wall)
	s.TargetMS = ms(target)
	s.Pass = !s.Eligible || s.P95 <= target
	return s
}

// percentile 用 nearest-rank 取分位数（p ∈ [1,100]）。
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := (p*len(sorted) + 99) / 100 // ceil(p/100 * n)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// ms 把 duration 转成毫秒（浮点，保留 3 位小数精度）。
func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }

// Aggregate 把多组 Summary 汇总成「所有参与判定的用例里最差的 p95」。
//
// 报告结论用这个数：只要有一个必须达标的用例超过阈值，整体就不是达标。
func Aggregate(summaries []Summary) (worst Summary, failed []string) {
	worst = Summary{Case: ""}
	for _, s := range summaries {
		if !s.Eligible {
			continue
		}
		if worst.Case == "" || s.P95 > worst.P95 {
			worst = s
		}
		if !s.Pass {
			failed = append(failed, s.Case)
		}
	}
	return worst, failed
}
