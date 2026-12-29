# ADR 0011：迁移只搬 base 列，派生事实在目标侧重算；未映射的表/列默认拒绝

- 状态：已采纳
- 日期：2026-12-03
- 影响范围：`internal/migrate`（映射表、源 schema 探测、`Config.AllowUnmapped`）、
  两后端新增 `RecomputeGroupHeads`、`cmd/ysmcloset` 的 `--allow-unmapped`
- 关联：ADR 0001（存储后端）、ADR 0003（版本组）、规格 §3.1

## 背景

一次独立评审逐行对照 `internal/migrate` 的映射表与两个后端的实际 schema，得到两个事实：

1. `tables` 里**没有** `model_groups`，`models` 的映射停在 10 列（没有 `group_id` /
   `version_label` / `version_sort` / `notes` / `group_locked`），`roots` 少了
   `filename_tags`（ADR 0002 的逐根同步开关）。
2. 迁移的校验只数**映射里那些表**的行数，源库里多出来的表/列一律静默忽略。

合起来的后果是"绿灯下的数据丢失"：`ysmcloset migrate-from-sqlite` 成功退出，然后版本组、
版本号、人工归组、用户手写的备注、逐根同步开关全部消失。`doctor` 也不会告警，
因为物化列本身仍然自洽（都退化成"未分组"）。

这条 ADR 记录三件事：补哪些映射、为什么**不**搬派生列、以及如何让这类缺口**不可能**
再静默发生。

## 决定

### 1. 补映射

- `model_groups`（`id / group_key / title / manual / created_at`）；MariaDB 的
  `group_key_hash` 是 SHA2 生成列，不搬（目标侧由 `group_key` 的 UNIQUE 表达）。
- `models` 增补 `group_id / version_label / version_sort / notes / group_locked` 为
  **可选列**：老库（0004/0006 之前）没有它们时按"未分组 / 空 / 0"补默认值，
  与"迁移前后行为不变"一致。
- `roots` 增补 `filename_tags`（缺列时按 `0`＝未开启补）。
- 反向迁移共用同一份映射表（`tables` 是唯一真相），因此两个方向一起修好。

### 2. **不**搬 `is_group_head` / `group_version_count`

它们是**派生事实**（谁版本最高、组内共几个版本），不是数据：

- 老库根本没有这两列（0006 之前），搬不了；
- 新库里它们也可能与搬过来的 base 列不自洽（迁移是一次快照拷贝）；
- 把"某一刻的计算结果"当数据搬，等于给目标库埋一个无法自证的假设。

改为：迁移写完 base 列之后调用新增的 `RecomputeGroupHeads(ctx, *sql.DB)` 在目标侧重算，
再由 `verify` 断言"组头 == 现算"，不收敛就让迁移失败。这个函数同时也是运维修复入口
（`GroupHeadMismatches > 0` 时用它修回），与 `migrations/0006|0008` 里的回填是同一句 SQL。

### 3. 未映射的表/列**默认拒绝**

`readSourceSchema` 先探源库的真实 schema（`sqlite_master` / `information_schema`
+ `SELECT * … LIMIT 0` 取列名），然后：

- 必需列缺失 ⇒ 硬错误（源库太旧）；
- 可选列缺失 ⇒ 用 SQL 字面量补默认值（不触发整表重读）；
- 非空的未知表、未知列 ⇒ **迁移失败**并逐项点名，除非显式 `--allow-unmapped`
  （此时进 `Warnings`，列出丢了什么）。

白名单 `ignoredSourceTables` / `ignoredSourceColumns` 的必要性由代码回答：FTS5 影子表、
`model_terms`（反而方向的实现细节）、生成列（`path_hash` / `rel_path_hash` /
`dedupe_active` / `group_key_hash`）、以及上面那两列派生事实。

顺带修掉一个**只在老库出现**的静默降级：旧实现是"读到列不存在就整表降级重读、所有可选列
一起补默认值"。若某个库 `roots` 有 `trusted`、没有 `download_enabled`，`trusted` 会被
静默换成 0——把可信根降级成不可信。逐列探测让每一列各自决定"搬还是补默认"。

### 4. 迁移正文必须能重放

`0002` 的 `ALTER TABLE sources ADD KEY …` 是唯一没有 `IF NOT EXISTS` 的 DDL。MariaDB 的
DDL 隐式提交，"正文成功 + 版本记录失败"之后下一次 `Open` 会重放正文，重放报
`ERROR 1061 Duplicate key name` ⇒ **服务永久起不来**。已补 `IF NOT EXISTS`，并新增
`TestMigrationsReplayTwice`（每条正文连续跑两遍）作为长期守卫。

同时记一条实测边界：`ADD COLUMN IF NOT EXISTS` / `ADD KEY IF NOT EXISTS` 在 MariaDB 里
**只比名字**。同名不同定义（例如早期手工建的 `is_group_head TINYINT DEFAULT 0`）不会收敛，
迁移会"成功"但不修正定义。目前由 `0006` 的回填把值写对，定义漂移本身仍需要运维核对；
要彻底解决得加 `information_schema` 断言，尚未做（见"未做"）。

## 后果

- **正面**：上线路径不再丢版本组/备注/同步开关；任何"加了表或列却忘了补映射"都变成
  迁移失败 + 点名，而不是静默丢弃。三条用例都做了变异验证（去掉映射/去掉
  `IF NOT EXISTS` 会失败）。
- **负面**：迁移多一次 schema 探测与一次全量组头重算（50k 行一条集合更新，<1 s）；
  老库升级若真有不认识的表，需要加 `--allow-unmapped` 才能继续（这是有意的摩擦）。
- **接口**：`migrate.Config.AllowUnmapped`（新）、`--allow-unmapped`（两个方向都有）；
  两后端各新增一个导出函数 `RecomputeGroupHeads`。

## 未做（明确记录）

- 迁移 DDL 的**定义**漂移检测（只比名字）。要做得对需要按列比对
  `information_schema.COLUMNS.DEFAULT` 与 `STATISTICS` 的列序，属于运维核对工具的范畴。
- 由数据库自己完成的级联（删 root/source 级联删 `models`、删组把 `group_id` 置
  `ON DELETE SET NULL`）**不会**重算组头。当前没有删除根/组/来源的命令，所以不可达；
  将来接入删除时必须"删前记组、删后 `RecomputeGroupHeads`"，不能依赖级联。
