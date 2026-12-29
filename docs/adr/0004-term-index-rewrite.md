# ADR 0004：检索词元表按差集重写（无变化零写）

- 状态：已采纳
- 日期：2026-11-30
- 影响范围：`internal/persistence/mariadb/terms.go`（`recomputeTerms`、新增 `deleteTerms` /
  `readExistingTerms` / `termsForRow` / `diffTermSets`）
- 关联：ADR 0001（MariaDB 为主后端，SQLite 语义等价）、ADR 0003（版本管理写路径）

## 背景

MariaDB 侧没有 FTS5，检索索引是一张词元表 `model_terms(model_id, term)`（整词 + 1-gram +
2-gram，见 `terms.go` 文件头）。原先的维护方式是**整段删 + 整段重新插**：

```sql
DELETE FROM model_terms WHERE model_id = ?;          -- 一次区间删除
INSERT INTO model_terms (model_id, term) VALUES ...;  -- 该模型的全部词元
```

2026-11-30 用 `ysmcloset-bench gen -models 50000 -group-size 2`（4 写手、每事务 200 个模型）
灌基准库时**稳定复现 1213 死锁**，`WithTx` 的三次尝试全部撞死，灌库在约 2,600 个模型处
中断。InnoDB 的 `LATEST DETECTED DEADLOCK` 记录显示：两个事务同时在同一页等
`PRIMARY` 的 supremum `insert intention` 锁，而双方都持有该页上同一模型（`model-0002600`）
的一批 X 记录锁。

追下去发现这段重写在**根本不需要**的场合也在发生：

| 场合 | 词元是否变化 | 旧行为 |
|---|---|---|
| 只改标签 / 备注 | 否（标签不进词元表） | 整段删插约 200 行 |
| `reindexTagModels`（标签改名/合并/删除） | 否 | **对每个引用该标签的模型**各删插一次 |
| 名字没变的重扫 | 否 | 整段删插 |
| 只改显示名、`search_key` 未重算 | 只增（旧检索键仍应命中） | 整段删插 |

一次标签编辑因此会写约 200 行词元、动两棵索引；标签重命名在 3,000 个模型上就是 3,000
次删插。这既是纯空转，也是死锁的驱动因素：`DELETE ... WHERE model_id = ?` 在该模型的
PK 区间上加 next-key 锁（含两侧间隙），随后的 `INSERT` 又在索引尾部要 insert intention
锁——两个写手各自删插**相邻** `model_id` 时，正好构成"你的间隙里有我要插的行"的环。

## 决策

`recomputeTerms` 保留原有**不变量**（"词元恒等于按当前行重算的结果"），改变的是**达到它的写量**：

1. 用 `termsForRow(display_name, search_key)` 作为"应该是什么"的唯一实现；
2. 用 `readExistingTerms`（`SELECT term ... ORDER BY term`，仅覆盖索引）读出"现在是什么"；
3. **两者相同 → 一条写语句都不发**（零写、零锁，只剩一次区间读）；
4. 不同 → 求差集，只删 `have−want`、只插 `want−have`；删除用精确键
   `WHERE model_id = ? AND term IN (...)`，让扫描范围只覆盖真正要删的行，而不是整段区间。

`search_key` 未重算时旧检索键的词元**仍在表里**（这是原有设计：避免"改名后立刻搜不到"），
差集写法自然保留了这一点——旧词元没有被删，只是不再新增。

## 为什么不是别的方案

| 方案 | 否决理由 |
|---|---|
| 把隔离级别改成 READ COMMITTED 以消除间隙锁 | 全局语义变更，事务内"读判定与写同快照"的假设要靠 RR 保证；影响面远超这次问题 |
| 只加重试次数/退避 | 治标：每次重试仍要整段重写，冲突窗口不缩小；而且真正的问题是空转 |
| 把 `reindexTagModels` 直接改成 no-op | 它是有意保留的扩展点（标签将来若要进词元表，两条改名路径必须同时覆盖）；改成"读一遍确认无变化"既保留扩展点又不付费 |
| 按 `updated_at`/`display_name` 提前判断是否重算 | 会绕过"确认无变化"这一步，历史漂移就再也修不回来；读一遍差集更便宜且能自愈 |
| 用 `REPLACE INTO` 一次完成 | `REPLACE` 是"删+插"，锁足迹比差集更大，且会重置未变化的行 |

## 后果

- **死锁消失**：同一 `gen` 配置（4 写手 × 200 模型/事务）连续两次跑完 50k 数据集，此前
  3/3 在 2,600 模型处中断。并发写不再走"整段删插"这条路。
- **写放大下降**：标签编辑 / 备注编辑 / 无变化重扫的词元写从约 200 行降到 **0 行**；
  只改显示名时只写新增词元。
- **两个后端在写放大上也对齐了**：SQLite 侧靠 FTS5 触发器同步，触发器只对
  `UPDATE OF name, body` 生效，标签编辑本来就不触发——此前 MariaDB 侧是唯一的例外。
- **代价**：每次 `recomputeTerms` 多一次覆盖索引区间读（该模型全部词元，通常几十到几百行）。
  相对省掉的删插与锁，这是纯收益；`ReindexAll`/`reindexTagModels` 这类批量路径尤其明显。
- **不掩盖问题**：差集会如实发现表里的漂移并修回去（对比"提前跳过"），因此不变量仍然
  可被 `doctor` 类自检与用例覆盖（`TestPatchTagOnlyDoesNotRewriteTermRows` 等）。

## 附带的独立加固：事务重试的次数与抖动

死锁的**根因**是上面那段空转删插，修掉它之后 `gen` 不再撞死锁；但"三次尝试 + 固定退避"
本身还有一个独立弱点，值得同时修掉（两者无依赖，可以分开评估）：

确定性退避会让**输家同步重撞**——N 个写手同时拿到 1213、都睡 10ms、再同时醒来抢同一批行。
用 `.toolchain/tmp/deadlocklab` 在真实 `model_terms` 形状的表上复刻"整段删 + 整段插"
写负载（8 写手 × 40 事务 × 25 模型 × 50 词元 × 3 轮，共 960 个事务）：

| 策略 | 整事务失败 | 失败率 | 首轮 1213 次数 | 墙钟 |
|---|---:|---:|---:|---:|
| attempts=3，无抖动（原） | 16 | 1.67% | 72 | 7.34 s |
| attempts=3，抖动 10ms | 7 | 0.73% | 43 | 7.53 s |
| attempts=5，无抖动 | 0 | 0% | 28 | 7.48 s |
| **attempts=5，抖动 10ms（采纳）** | **0** | **0%** | **22** | **7.31 s** |

结论：两个旋钮都有效，且**不拖慢正常写**（墙钟没有变化——重试只在真冲突时付费）。
采纳 5 次 + 10ms 抖动；最坏多付等待约 140ms（10+20+30+40 加抖动），只发生在写请求
连撞四次死锁时。`internal/persistence/mariadb/db_retry_test.go` 钉住"5 次""抖动确实存在"
"最坏等待 ≤ 200ms"三条性质。

## 验证

- `internal/persistence/mariadb/terms_rewrite_test.go`（确定性、不依赖并发时序）：
  只改标签 / `reindexTagModels` / 词元未变的重算 → `DELETE FROM model_terms`、`INSERT INTO
  model_terms` 各 **0 条**；追加一个词 → 只写差集，不删旧词元；整体换名 + 重算检索键
  → 旧词元全清、集合精确等于重算值。
- `tests/parity/`：同批数据分别灌 SQLite 与 MariaDB，检索/联想/分面快照逐字节一致。
- `ysmcloset-bench gen`：修复前 3/3 死锁中断，修复后 2/2 跑完（见上）。
