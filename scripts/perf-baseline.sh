#!/usr/bin/env bash
# YSMCloset 性能基线一键复现（设计稿 §10）。
#
# 用法：
#   scripts/perf-baseline.sh                 # 50,000 模型 / 250,000 关联（约 5-10 分钟）
#   scripts/perf-baseline.sh --quick         # 2,000 模型，用于快速冒烟
#                                            # 注意：gen 会 DROP 并重建基准库，--quick 会把
#                                            # 已有的 50,000 数据集覆盖成 2,000（--skip-gen 不会）
#   scripts/perf-baseline.sh --skip-gen      # 复用已有 ysmcloset_bench 库（只重跑测量）
#   scripts/perf-baseline.sh --models 10000  # 自定义规模
#   scripts/perf-baseline.sh --group-size 3  # 生成「有组库」：每 3 个模型一组
#                                            # （经 modelversion.Parse + Models.AssignGroup
#                                            #  写 model_groups / group_id / version_label；
#                                            #  0 = 不分组，默认）
#   scripts/perf-baseline.sh --no-analyze    # 生成后不跑 ANALYZE TABLE（只用于复现
#                                            # 「统计信息缺失 → 收敛查询走 BNL 坏计划」）
#   scripts/perf-baseline.sh --grouped=false --skip-gen   # 逐版本（不做组收敛）
#
# 产物：
#   .data/perf/gen.json                 数据集摘要 + 本机规格
#   .data/perf/serial.json              单并发分位延迟
#   .data/perf/concurrent.json          10 并发分位延迟
#   .data/perf/explain.md               慢查询的真实 SQL + EXPLAIN/ANALYZE
#
# 脚本只做「跑起来」：报告 docs/compat/perf-baseline.md 里的每个数字都对应下面
# 某一条命令的输出，命令本身写在报告的「复现」小节里。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

MODELS=50000
SEED=42
# 单写入者：并发写会在 sources 的间隙锁上互相死锁，且每个模型都要递增 settings
# 里的 catalog_epoch（多写入者本来也在这行上串行），并行没有收益。实测单写 206 模型/秒。
WORKERS=1
CHUNK=200
ITERATIONS=100
CONC_ITERATIONS=500
CONCURRENCY=10
WARMUP=50
SKIP_GEN=0
DB=ysmcloset_bench
GROUP_SIZE=0
ANALYZE=1
GROUPED=1

while [ $# -gt 0 ]; do
  case "$1" in
    --quick) MODELS=2000; ITERATIONS=50; CONC_ITERATIONS=100; shift ;;
    --skip-gen) SKIP_GEN=1; shift ;;
    --models) MODELS="$2"; shift 2 ;;
    --seed) SEED="$2"; shift 2 ;;
    --workers) WORKERS="$2"; shift 2 ;;
    --db) DB="$2"; shift 2 ;;
    --concurrency) CONCURRENCY="$2"; shift 2 ;;
    --group-size) GROUP_SIZE="$2"; shift 2 ;;
    --no-analyze) ANALYZE=0; shift ;;
    --grouped) GROUPED="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,24p' "$0" | sed 's|^# \?||'
      exit 0 ;;
    *) echo "perf-baseline: 未知参数 $1" >&2; exit 2 ;;
  esac
done

OUT="$ROOT/.data/perf"
mkdir -p "$OUT"

echo "== 1/5 环境 =="
# shellcheck disable=SC1091
. scripts/env.sh
scripts/mariadb.sh start >/dev/null
scripts/mariadb.sh initdb >/dev/null
# shellcheck disable=SC1091
. scripts/ci-local-mariadb.sh >/dev/null

echo "--- 本机规格（报告里用的就是这些数）---"
echo "vCPU（nproc）: $(nproc)"
awk -F: '/MemTotal/{printf "内存总量: %.2f GiB\n", $2/1048576}' /proc/meminfo
awk -F: '/model name/{print "CPU: " $2; exit}' /proc/cpuinfo
if [ -r /sys/fs/cgroup/cpu.max ]; then
  echo "cgroup CPU 配额: $(cat /sys/fs/cgroup/cpu.max)"
fi
df -h "$ROOT" | tail -1
scripts/mariadb.sh sql -e "SELECT VERSION() AS mariadb_version, @@innodb_buffer_pool_size/1048576 AS buffer_pool_mib" 2>/dev/null

echo
echo "== 2/5 编译 =="
BIN="$ROOT/.toolchain/tmp/ysmcloset-bench"
go build -o "$BIN" ./cmd/ysmcloset-bench
echo "ok: $BIN"

COMMON=(-db "$DB")

echo
echo "== 3/5 生成数据集（模型=$MODELS seed=$SEED workers=$WORKERS group-size=$GROUP_SIZE analyze=$ANALYZE）=="
if [ "$SKIP_GEN" = "1" ]; then
  echo "跳过（--skip-gen）：复用现有库 $DB"
else
  GEN_EXTRA=()
  [ "$ANALYZE" = "1" ] || GEN_EXTRA+=(-analyze=false)
  "$BIN" gen "${COMMON[@]}" -models "$MODELS" -seed "$SEED" -workers "$WORKERS" \
    -chunk "$CHUNK" -group-size "$GROUP_SIZE" "${GEN_EXTRA[@]}" -json "$OUT/gen.json"
fi

echo
echo "== 4/5 压测（预热 $WARMUP 轮 → 单并发 → $CONCURRENCY 并发）=="
"$BIN" run "${COMMON[@]}" -grouped="$GROUPED" -concurrency 1 -iterations "$ITERATIONS" -warmup "$WARMUP" \
  -json "$OUT/serial.json" | tee "$OUT/serial.md"
echo
"$BIN" run "${COMMON[@]}" -grouped="$GROUPED" -concurrency "$CONCURRENCY" -iterations "$CONC_ITERATIONS" \
  -warmup 0 -json "$OUT/concurrent.json" | tee "$OUT/concurrent.md"

echo
echo "== 5/5 执行计划（slow_log → EXPLAIN / ANALYZE）=="
"$BIN" explain "${COMMON[@]}" -json "$OUT/explain.json" > "$OUT/explain.md"
echo "ok: $OUT/explain.md（$(grep -c '^### ' "$OUT/explain.md") 条语句）"

echo
echo "全部完成。产物在 $OUT/"
