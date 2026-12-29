# ADR 0009：逐组补正那条 SQL 已到「每组一次点查」的地板，不再优化

- 状态：已采纳（结论是"不改"，证据留档以免重走）
- 日期：2026-12-02
- 影响范围：无代码改动（只有 `correction_shape_bench_test.go` 这个可复现的基准）
- 关联：ADR 0008（回退集判据）、规格 §14.2

## 背景

`correctedGroupHeads` 为回退集 H 里的每个组求"最高可见版本 + 可见计数"：

```sql
SELECT t.id, t.gid, t.cnt, t.updated_at FROM (
  SELECT m.id, m.group_id, m.updated_at,
         COUNT(*) OVER (PARTITION BY m.group_id) AS cnt,
         ROW_NUMBER() OVER (PARTITION BY m.group_id
                            ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC) AS rn
    FROM models m JOIN sources s ON s.id = m.source_id
   WHERE m.group_id IN (<|H| 个 ?> ) AND <可见性/筛选>) t
 WHERE t.rn = 1
```

它是大 H 区制下写后重建的**最大单项**：|H|=6,500 组时 164 ms（h15 重建 300 ms 的 55%），
|H|=13,000 组时 141 ms。ADR 0007 记过一句"扫 106,592 行（应约 15,000）"，看起来像计划问题。

## 测量（`BenchmarkCorrectionShape`，h15 库，|H|=6,500，本机 4 vCPU，安静窗口）

四种形状，同一份数据、同一个事务模式：

| 形状 | 做法 | 每次耗时 | 结论 |
|---|---|---:|---|
| A 现状 | `group_id IN (6,500 个 ?)`，语句文本 ≈420 KB | **104 ms** | 基线 |
| B 临时表 | H 灌进 `ENGINE=MEMORY` 会话临时表，语句 JOIN 它（文本 ≈1 KB） | 116 ms | **更慢**：解析省下来了，但每组的点查一点没少 |
| C 只计数 | 与 A 同 WHERE，只回 `COUNT(*)` | 98 ms | 窗口函数 + 输出只占 **~6 ms** |
| D 去可见性谓词 | 与 A 同，但 `AND 1 = 1` | 106 ms | 可见性谓词**不是**成本 |
| E 覆盖索引 | 另建 `(group_id, version_sort, updated_at, id)` 后重跑 A | 120 ms | **更慢**（索引变宽，优化器改选它但没省下探测） |

## 结论

A≈C≈D≈E，唯一有差别的 B 是更慢。也就是说这 100 ms 就是**6,500 次索引探测本身**
（约 15 µs/组；同机的分面批查询也是 ~10 µs/个 id，同一量级）。窗口函数、语句解析、
可见性谓词、索引覆盖度都不是瓶颈——它们各自只值几毫秒，或干脆让事情更糟。

**所以这条 SQL 不再优化**。要更快只剩两条路，都不划算：

1. **减少要补正的组数** —— 这已经由 ADR 0008 的比例阈值做掉了（需要补正的组超过总组数
   一半就退回现算，而现算在大 H 上并不更快）；
2. **换数据模型**（例如把"每组可见代表"物化成一张表，由写路径维护）——那要把 §14 的
   ACL 不变量再实现一遍，收益上限是把 300 ms 降到 ~200 ms，风险与 ADR 0007/0008 的
   两轮 ACL 修复同量级。**不做**。

## 留档

`internal/persistence/mariadb/correction_shape_bench_test.go` 保留了这五种形状的基准
（库不在就 Skip）。任何人想再来一次，先跑它：

```
YSMCLOSET_BENCH_DSN=$(echo "$YSMCLOSET_DB_DSN" | sed 's#/ysmcloset?#/ysmcloset_bench_h15?#') \
  go test ./internal/persistence/mariadb/ -run '^$' -bench CorrectionShape -count=1 -benchtime=6x
```
