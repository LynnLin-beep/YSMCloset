# ADR 0006：组头定序改由降序索引承担

- 状态：已采纳
- 日期：2026-11-30
- 影响范围：`internal/persistence/mariadb/migrations/0007_models_head_desc.sql`（新增索引）、
  读路径 SQL 不变（优化器自动改走新索引）
- 关联：ADR 0001（MariaDB 主后端）、ADR 0005（分面并行——同一块工作的前一步）

## 背景

§14 的物化组头把「代表版本」物化成 `models.is_group_head`，读路径按
`(updated_at DESC, id ASC)` 定序取头。列表页（`limit>0`）分支的 SQL 是：

```sql
SELECT m.id, m.group_version_count, m.updated_at
  FROM models m WHERE m.is_group_head = 1
 ORDER BY m.updated_at DESC, m.id ASC LIMIT ?
```

`0006` 建的 `idx_models_group_head (is_group_head, updated_at, id, group_version_count, group_id)`
物理顺序是 `(ASC, ASC)`：正扫得到 `(DESC, DESC)`、反扫得到 `(ASC, DESC)`，**给不出**
`(DESC, ASC)` 这个混合方向。于是 MariaDB 只能把这 25,000 行全部取出来 filesort，
再取前 251 行。

50k×2 实测：这条 SQL **18.5–32.8 ms**，而写后重建每次未命中都要跑一次（§11.12 的分面
并行之前，它仅次于分面段）。

## 决策

新建一棵**降序**索引（MariaDB 10.8+ 支持 DESC 键，本项目锁定 10.11）：

```sql
ADD KEY idx_models_head_desc (is_group_head, updated_at DESC, id ASC, group_version_count)
```

列序与 `0006` 相同，只把 `updated_at` 标成 `DESC` —— 让**混合定序变成索引的物理顺序**。
查询 SQL 一个字都不改，优化器自己改走新索引。

为什么不是在 `0006` 里直接改列序：混合方向是**方向**问题，不是**列序**问题；任何
全 ASC 或全 DESC 的列序都造不出 `(DESC, ASC)`。也不能把 ORDER BY 去掉（分页要的是
"前 N 行"，去掉就变成"任意 N 行"）。

## 后果

同一份数据、同一条 SQL（`SHOW PROFILES`）：

| 索引 | 耗时 | 计划 |
|---|---:|---|
| `idx_models_group_head`（FORCE） | 18.5–32.8 ms | `Using where` + **filesort 25k 行** |
| `idx_models_head_desc`（FORCE） | **0.33–0.47 ms** | `Using index`（索引序取 251 行即止） |

写后重建端到端（`writelab`，n=10，同日同机同数据集）：**197 → 172–175 ms**（min 161.9）。

- **代表 id 快照那条查询不变**：它是"整份快照"，SQL 里**不带** ORDER BY（排序在 Go 侧
  做，§14 已记录"带 ORDER BY 的整份扫描 55–62 ms vs 不带 16–20 ms"）。新索引对它也是
  覆盖索引，优化器实测改走 `idx_models_head_desc`（`Using index`），**没有退化**。
- **代价**：`models` 多一棵二级索引。组头变化与 `updated_at` 变化各多维护一棵树；
  50,000 行建索引实测 < 1 s（50 万行按线性外推 5–10 s，**未实测**）。
- **SQLite 侧未同步**（有意）：SQLite 是备选后端（ADR 0001 已定主后端是 MariaDB），
  `0008_model_group_head.sql` 里的同名索引仍是全 ASC，因此**它在这条查询上仍会 filesort**。
  这是已知的、有意的不对称：备选后端的性能不是验收目标，而多一棵索引意味着备份/迁移
  两套 schema 继续分叉。若将来 SQLite 变成主后端，把 `0007` 照抄成 `0009` 即可。
- **不改变语义**：索引不影响结果集与顺序，只影响取数路径；分页结果的正确性由既有的
  "偏移提示 + (updatedAt,id) 核对"与游标用例守着。

## 验证

- `TestMigration0007HeadDescIndex`：断言索引列序与**每一列的方向**（`information_schema
  .statistics` 的 `COLLATION`，D = 降序），并断言那条 SQL 的 `EXPLAIN` 里没有
  `Using filesort`（只断言 schema 不够：索引建对了但没被选上时，SQL 与 schema 都没变，
  只有耗时变了）。
- `TestMigration0007Idempotent`：`ADD KEY IF NOT EXISTS` 连跑两遍不报错、只留一棵索引
  （存量库升级与本机手改过 schema 的库都会重跑）。
- 端到端：`writelab` 197 → 172–175 ms（§11.13）。
