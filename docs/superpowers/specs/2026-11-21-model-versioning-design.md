# 模型版本管理设计（媒体库式）

- 日期：2026-11-21
- 状态：已批准（用户确认）
- 决策记录：[ADR 0003](../../adr/0003-model-versioning.md)
- 关联：ADR 0002（文件名 ↔ 标签，版本词元与文件名体系共存）

## 1. 问题与目标

作者发布同一模型的多个版本（`1.0`、`1.1`、`2.0`），在源目录里是多个文件/目录。
现状是"一个来源一条记录"，导致同一模型刷屏、版本关系丢失、无法按版本选择使用。

目标：

1. 同一模型的多个版本**归为一组**，列表里只出现一次；
2. 能看到该模型**有哪些版本**，并**选择版本**预览与下载；
3. 每个版本可以记录**备注**（典型：所需 YSM mod 版本）。

非目标（本轮不做）：

- 不做自动更新/订阅（发现新版自动拉取）；
- 不做版本删除/回滚语义（删除仍走来源对账）；
- 不做按版本差异对比（diff）;
- 不做 Range 断点续传下载。

## 2. 语义定义

### 2.1 组与版本

| 概念 | 定义 | 载体 |
|---|---|---|
| 组（group） | 一个"模型条目"，媒体库里的剧集/电影 | `model_groups` |
| 版本（version） | 组内的一个可独立预览/下载的来源 | `models` 行（现状不变） |
| 版本号（label） | `1.0`、`v2`、`1.2.3` 的原文 | `models.version_label` |
| 版本排序键 | 数值键 `major*1e12+minor*1e6+patch`（每段 <1e6） | `models.version_sort` |

**权限不上升到组**：标签、可见性、审核、发布状态仍按 `models` 判定。
组只做展示收敛与选择入口，永不扩大可见范围。

### 2.2 版本词元识别

输入：来源相对路径的最后一段，去掉扩展名后的名称。

| 形式 | 识别 | 备注 |
|---|---|---|
| `v`/`ver`/`version` + 数字（1–3 段，可带点） | 是 | 不区分大小写 |
| 带点数字 `1.0`、`1.2.3`、`2.10` | 是 | 至少两段 |
| 纯整数 `002`、`3` | 否 | 真实素材里大量是编号，识别会误并 |
| 数字后还有其它词元（`1.0_beta`） | 否（视为名称） | 有意的保守规则 |

- 分隔符：`_`、`-`、空格；连续分隔符与首尾空白先规范化。
- 组键 = 去掉版本词元后的名称，经 `textnorm.Normalize` 归一（大小写/全半角/空白）。
- 无版本词元 → 组键 = 全名，版本号为空，排序键 0（即"未标版本"）。

### 2.3 排序

- 版本号降序 = 从新到旧；同版本号按 `updated_at DESC, id ASC`。
- 无版本号的版本排在所有有版本号之后（`version_sort = 0`）。
- `1.10` 必须大于 `1.9`（因此必须数值键，不能用字符串比较）。

## 3. 数据模型

### 3.1 新表

```sql
CREATE TABLE model_groups (
  id          VARCHAR(40)  NOT NULL PRIMARY KEY,
  group_key   VARCHAR(255) NOT NULL,
  group_key_hash CHAR(64)  AS (SHA2(group_key,256)) PERSISTENT,  -- MariaDB 10.11 不接受生成列带 NOT NULL（实测 ERROR 1064）
  title       VARCHAR(255) NOT NULL,
  manual      TINYINT(1)   NOT NULL DEFAULT 0,   -- 人工创建/改名过
  created_at  BIGINT NOT NULL,  -- 微秒，与 0001 全库时间编码一致（micro()/fromMicro()）
  UNIQUE KEY uk_model_groups_key (group_key_hash)
);
```

SQLite 侧同列（`group_key` 直接 UNIQUE，无需哈希列）。

### 3.2 `models` 增列

| 列 | 类型 | 说明 |
|---|---|---|
| `group_id` | `VARCHAR(40) NULL` | FK → `model_groups(id)`，NULL = 未分组（历史数据回填前的暂态） |
| `version_label` | `VARCHAR(32) NOT NULL DEFAULT ''` | 原文版本号 |
| `version_sort` | `BIGINT NOT NULL DEFAULT 0` | 数值排序键 |
| `notes` | `VARCHAR(1000) NOT NULL DEFAULT ''` | 备注（YSM mod 版本要求等） |
| `group_locked` | `TINYINT(1) NOT NULL DEFAULT 0` | 1 = 人工调整过，自动分组不再动它 |

索引：`(group_id, version_sort)`（升序即可反向扫）支撑组内取最高版本；`group_id` 上外键 `ON DELETE SET NULL`。

### 3.2.1 `roots` 增列

| 列 | 类型 | 说明 |
|---|---|---|
| `download_enabled` | `TINYINT(1) NOT NULL DEFAULT 1` | 该根是否允许下载原包（全局开关之外的第二道收紧） |

默认 1 表示"不额外限制"；真正的总开关是 `YMM_ALLOW_PACKAGE_DOWNLOAD`（默认关）。

### 3.3 迁移

- MariaDB `0004_model_groups.sql`、SQLite `0006_model_groups.sql`：仅建表 + 加列（不写数据）。
- 历史数据回填：**启动时幂等执行**（`internal/ingest` 的 `BackfillGroups`），
  只处理 `group_id IS NULL AND group_locked = 0` 的行，分批（每批 500）避免长事务。
- 回滚：无 down 迁移；回滚靠备份恢复（与既有口径一致）。

## 4. 读路径收敛

### 4.1 可见集内收敛

在 `SearchVisible` 的可见集派生表里加窗口函数：

```sql
ROW_NUMBER() OVER (
  PARTITION BY COALESCE(m.group_id, CONCAT('model:', m.id))
  ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC
) AS rn,
COUNT(*) OVER (
  PARTITION BY COALESCE(m.group_id, CONCAT('model:', m.id))
) AS version_count
```

外层 `WHERE rn = 1`。要点：

- **先做可见性过滤，再收敛**：被 ACL 挡掉的版本不参与竞选、不计入 `version_count`；
- 收敛发生在同一条语句内，分页/游标仍按收敛后的行计算（不会出现"翻页重复"）；
- 分面与总数都基于收敛后的集合（避免列表 1 条、分面 3 个的不一致）；
- 组内无可见版本 → 组不出现。

### 4.2 不受影响的地方

- `/admin/reviews`（审核队列）：**不收敛**，每个待审版本独立；
- `/models/{id}` 详情：按版本取，`group` 字段给出同组信息；
- 预览/资源端点：仍按模型（版本）粒度。

### 4.3 游标稳定性

既有游标是 `(updated_at, id)`，**保持不变**（改游标会破坏已发出的 `CURSOR_STALE` 语义）。
收敛后"代表版本"可能随新版本发布而变化，因此翻页期间同一组可能出现一次重复或跳过——
这与既有"翻页期间数据变化"的限制同类，明确写入文档，不引入快照隔离。

## 5. API

### 5.1 新增/变更

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/models` | 列表（默认按组收敛；`?grouped=false` 返回逐版本） |
| GET | `/models/{id}/versions` | 同组可见版本列表（按版本号降序，含 `isCurrent`） |
| PATCH | `/models/{id}` | 新增可选字段 `notes`（≤1000，编辑者+，If-Match） |
| GET | `/models/{id}/package` | 下载该版本源包（默认关闭，见 §6） |
| POST | `/admin/model-groups/{id}/members` | 人工并入：`{modelIds: []}`，置 `group_locked` |
| POST | `/admin/model-groups/{id}/split` | 人工拆出：`{modelIds: []}`，新组或独立 |
| PATCH | `/admin/model-groups/{id}` | 改组标题（`manual = 1`） |
| GET | `/admin/model-groups` | 管理端组列表（含成员数、标题） |

### 5.2 Schema 变更

- `ModelSummary` 增：`groupKey`、`groupTitle`、`versionLabel`、`versionSort`、`versionCount`、`notes`（列表里也带，便于 UI 显示要求）
- `ModelDetail` 增：`group`、`versions[]`（与 `GET /versions` 同构）
- 新 `ModelVersion`：`modelId`、`versionLabel`、`versionSort`、`state`、`capability`、`previewUnavailableReason`、`notes`、`isCurrent`
- new `ModelGroup`：`id`、`groupKey`、`title`、`manual`、`memberCount`

### 5.3 错误码

- 组不存在 → 404；对不可见模型做组操作 → 404（不泄露存在性）
- 人工并入会与**可见**成员产生相同版本号 → 409 `DUPLICATE_VERSION`；只与**不可见**成员重复 → 409 `CONFLICT`（不透露是哪个标签，见 §9 的侧信道说明）
- 下载未开启 → 403 `DOWNLOAD_DISABLED`
- 未发布 / 来源 missing / 非 active：用例层返回 409 `SOURCE_UNAVAILABLE`，但**对 HTTP 客户端一律表现为 404**（可见性谓词已把它们折进"不可见=不存在"），避免探测侧信道
- 包超过上限 → 413 `PAYLOAD_TOO_LARGE`

## 6. 原包下载（受控）

- 开关：`YMM_ALLOW_PACKAGE_DOWNLOAD=1`（全局默认关）；单根可再关（`roots.download_enabled` 默认 1，作为二次收紧）。
- 端点 `GET /models/{id}/package`，前置条件全部满足才允许：
  1. 已认证 + 该版本**可见**且 `published`；
  2. 来源 `status = active`；
  3. 下载开关允许（全局 + 根）；
  4. 目标路径通过路径守卫：绝对路径落在根内、无符号链接、无 `..`、是普通文件或目录；
  5. 大小 ≤ `YMM_PACKAGE_MAX_BYTES`（默认 512 MiB），目录先估算再打包。
- 目录打包：现场生成 zip 到 `<data-dir>/tmp`，流式返回后删除；zip 内路径使用相对路径（不含根路径）。
- 响应头：`Content-Disposition: attachment; filename="<safe name>"`、`Content-Length`、`X-Content-Type-Options: nosniff`、`Cache-Control: private, no-store`。
- 审计：`model.package_download`（objectType=model，detail=`version=<label> bytes=<n>`）。
- 失败：任何守卫失败都在**打开流之前**返回错误，避免半截响应。

## 7. 备注

- 字段：`models.notes`（按版本）。
- 编辑：`PATCH /models/{id}` 的 `notes`；权限 = 该版本可编辑（编辑者/管理员，沿用标签编辑的判定）；
  超长 → 422；`If-Match` 沿用模型 `row_version`。
- 预填（尽力而为，不编造）：清单中若存在 `min_engine_version` 或 `format_version`，
  写入 `引擎要求：≥ <值>`；用户编辑过（非空）则不覆盖。
- 展示：详情页版本列表与模型卡片均显示备注；备注**不参与**检索权重与权限。

## 8. 前端

- 详情页：版本下拉（版本号 + 状态 + 备注摘要）、当前版本高亮；切换版本 → 加载该版本预览。
- 模型卡片：显示"共 N 个版本"徽标；备注有内容时显示一行截断文本。
- 下载按钮：`/models/{id}/package`；403 `DOWNLOAD_DISABLED` 时不显示按钮（或显示禁用态与原因）。
- 管理页（最小实现）：组列表 + 组内成员 + "拆出/并入"操作（选择模型后提交）。
- 编辑者：详情页备注编辑框（保存带 If-Match，冲突时提示刷新）。

## 9. 一致性与并发

| 场景 | 处理 |
|---|---|
| ingest 自动分组 vs 人工覆盖 | `group_locked=1` 的模型，ingest 只更新 `version_label/version_sort`，不改 `group_id` |
| 人工并入与可见成员重复版本号 | 409 `DUPLICATE_VERSION`，不写入 |
| 人工并入只与不可见成员重复版本号 | 409 `CONFLICT`（隐藏该成员的存在，代价是编辑者仍可 1:1 试探） |
| 回填与 ingest 并发 | 回填按 `group_id IS NULL` 过滤，且用 `ON CONFLICT DO NOTHING` 式幂等插入组 |
| 两个版本同时发布 | 组内代表版本由版本号决定，与发布时间无关 |
| 组键冲突（不同模型同名） | 同键即同组（这是特性），标题取最早一条；需要区分就人工拆分 |

## 10. 可观测性

审计事件：

| action | 触发 |
|---|---|
| `group.create` | 自动/人工新建组 |
| `group.merge` / `group.split` | 人工调整成员 |
| `group.rename` | 改标题 |
| `model.notes_update` | 修改备注 |
| `model.package_download` | 下载原包（含字节数） |

日志：回填进度（每批条数）、下载拒绝原因（守卫编号）。

## 11. 测试矩阵

| 层级 | 覆盖 |
|---|---|
| 单元 `internal/modelversion` | 版本识别表（正/负例）、排序键、组键归一、幂等 |
| 适配器 | 收敛正确（3 版本只出 1 行、`versionCount`、ACL 只挡 1 个）、分面/总数一致、回填幂等、`group_locked` 不被覆盖 |
| parity | 两后端 `groupKey/versionLabel/versionCount/notes` 逐字段一致 |
| 验收 | 列表收敛、选版本预览不同、备注 PATCH、人工拆分后两组、下载开关（关→403、开→200+审计）、版本号排序 `1.10 > 1.9` |
| 性能 | 收敛后分面/列表 p95 不劣化（对照 `docs/compat/perf-baseline.md` 数据） |
| 安全 | 路径穿越（`..`、绝对路径、符号链接）、不可见版本下载 → 404、超限 → 413 |

## 12. 兼容性与发布

- **破坏性语义变化**：`/models` 条数从"每来源一条"变为"每组一条"。发布说明必须写明；
  需要旧行为的调用方可加 `?grouped=false`（默认收敛）。
- 前端需同步更新（卡片徽标、版本选择器）。
- 新增迁移两个；老库升级后首次启动会回填（可观测日志）。
- 默认关闭下载，运维需显式开启并确认授权风险。

## 13. 风险

| 风险 | 缓解 |
|---|---|
| 误并组（`A_1.0` 与 `A 2.0`） | 人工拆分；文档说明归一规则 |
| 收敛导致分页/计数变化 | parity + 验收覆盖计数与分面一致性；发布说明标注 |
| 下载成为攻击面 | 默认关闭、路径守卫、大小上限、审计、无 Range |
| 回填在大库上耗时长 | 分批 + 只处理 NULL + 幂等；可单独 CLI 触发 |
| 窗口函数性能 | 用现有复合索引 + 实测 50k 数据；不达标则改为组内 `MAX(version_sort)` 关联 |

### 4.4 收敛后的两个可见语义（实测确认，必须写进对外文档）

1. **逐版本模式（`?grouped=false`）下 `versionCount` 恒为 1**：该字段的语义是"本次返回的这一行代表几个版本"，
   收敛时是组内可见版本数，不收敛时就是 1。`domain.ModelSummary.VersionCount` 的注释与 OpenAPI 描述按此写。
2. **分面只统计"代表版本"上的标签**：某个标签若只挂在被收敛掉的非代表版本上，在默认（收敛）列表的分面里
   **不会出现**；`grouped=false` 时出现。这是 §4.1「分面与总数基于收敛后集合」的直接后果，
   需要在发布说明与端到端用例里显式体现，避免被当成丢标签的 bug。

### 4.5 已知性能代价（实测，20k 模型）

收敛需要"全扫可见集 + 分组"，`ORDER BY updated_at LIMIT` 失去提前停止能力：

| 场景 | 逐版本（旧快路径） | 聚合收敛 |
|---|---:|---:|
| 列表条目 | 0.9–2.8 ms | 108–145 ms |
| 无关键词整页（items+count+facet） | 87–97 ms | 212–220 ms |
| 选择性关键词整页 | 1.0 ms | 1.2–1.3 ms |

结论：选择性查询几乎无影响；**无关键词浏览的代价是数量级的**。50k 下预计超过 §10 的 300 ms 线，
后续优化方向是写入路径物化（`is_group_head` / 组上 `head_model_id`）+ 受限标签的 ACL 回退查询，
而不是继续在 SQL 写法上打转（EXPLAIN 已证明瓶颈是分组与全扫，不是回表）。

### 9.1 残余侧信道（已接受，记录在案）

人工并入的重复版本号校验是**两级**的：与*可见*成员重复返回 `DUPLICATE_VERSION`，只与*不可见*成员重复返回通用 `CONFLICT`。
后者仍能让编辑者用"并入动作是否 409"以 1:1 的方式试探"某个我看不见的成员是否占用了版本号 X"——
任何基于"拒绝"的校验都会泄露这一点。接受它的理由：不泄露 ID、字节或标签名，且彻底关闭需要改产品语义
（例如允许同组重复版本号并打标）。若将来引入"组级可见性"，这条会自动消失。

### 9.2 备注编辑的副作用

`notes` 走 `PatchMetadata`，因此每次编辑都会更新 `updated_at`。列表按 `updated_at DESC` 排序，
且代表版本在 `version_sort` 平局时按 `updated_at` 取胜 —— 所以**改一条备注可能改变列表顺序，甚至翻转组内代表版本**。
这是"元数据变更也是变更"的直接后果，已在 runbook 与发布说明里写明。

### 4.6 分面/联想口径的最终决定（2026-11-22，50k 实测后）

曾尝试把分面/联想改成"按组键计数"（语义 = 加上该筛选会得到多少个组），以消除"只挂旧版本的标签在徽标里显示 0"
这一显示不一致。实现后 50k 实测否决：

- 正确实现要求每请求知道"哪些组含不可见版本"（否则会把不可见版本上的标签算进分面 = ACL 泄露），
  该集合在 50k 真实形状下必然超过 1024 条上限 → 按组计数的索引路径整条禁用；
- 每请求多付 93.8 ms 的隐藏组查询，连 `grouped=false` 与"无命中"也要付；
- 联想从 98 ms 退化到 470–510 ms；浏览仍 2.7–3.1× 预算。

**最终口径**：分面与联想都数**代表版本**（收敛后的行）。代价是"只挂非代表版本的标签"在徽标/联想里显示 0，
但用该标签筛选仍能筛出对应组（筛选语义是"任意版本命中"）。这是**已知的显示不一致**，写进发布说明；
若将来要消除它，正确路径是"计数缓存 + 按组计数的读路径"，而不是在检索 SQL 里现算。

## 10. 计数/分面缓存（2026-11-22，用户批准方案 A）

**动机**：50k 浏览超预算的根因是"一个请求扫三遍可见集"（分面 375 ms + 列表 275 ms + 总数 149 ms）。
列表那一遍省不掉（随游标变化、必须实时反映 ACL），所以只缓存**分面与总数**。

### 10.1 边界（安全不变量）

- 缓存内容：`TotalEstimate` + `Facets`（每类 ≤200 条）+ 生成时间。**绝不缓存 `Items`**。
- 因此缓存失效最多导致"共 N 个"与徽标数字短暂偏旧，**不可能多给或少给一条模型**，也不会越过 ACL。

### 10.2 键与共享

```
key = sha256(policyEpoch | catalogEpoch | ungrouped | 可见性签名 | 归一关键词 | 排序后的分面筛选)
```
- 可见性签名 = 用户所属组 ID **排序后**拼接（不含 userID）：可见性只由组决定 → 同组用户共享一份。
- 不含 cursor/limit → 翻页共用同一份缓存。

### 10.3 失效

1. 代次：`catalogEpoch`（目录/标签/组/发布/来源状态）+ `policyEpoch`（策略/成员）→ 键自然变化；
2. TTL（默认 30 s，可配）：兜底漏 bump 的路径；
3. LRU 容量：默认 512 条 / 32 MiB。

### 10.4 代次覆盖修复（本次一并做）

实况核对（2026-11-22）：审核通过/驳回**已经**由 `internal/catalog/review.go` bump（`catalog_bumps` 用例覆盖），所以审核侧无需补；真正缺的是**扫描对账导致的来源状态变化**。本次补：
- 扫描器在**完整对账成功后**（`MarkMissingNotSeen` 那条路径）bump 一次；`Complete=false` 时不 bump；
- ingest 逐来源发布不逐条 bump（一个 settings 行会被打成热点），依赖 TTL 兜底（≤30 s）；
- **所有权**：`catalogEpoch` 的 bump 只在"改目录/可见性的事务"里做，单一 owner，避免同一动作被两层各 bump 一次。

### 10.5 读路径

命中时把 `SearchSpec.SkipFacets/SkipTotal` 置真调用适配器（跳过 5 条分面查询与窗口计数，只取列表）；
未命中时整查一次并回填。同一键并发未命中走**单飞**，避免把回源放大成并发数倍。

### 10.6 预期与验收

按 50k 实测推算：无组浏览 297–302 → ≈275–285 ms；有组 775–926 → ≈280–300 ms（本机 2 vCPU 下"压线"，
§10 目标机 4 vCPU 才有舒适余量）。验收要求：命中时**不发分面/计数查询**（SQL 形状断言）、
代次变化后必然 miss、TTL 到期后回源、并发 10 请求同一键只回源 1 次、以及 50k 重测数字。

## 11. 代表 id 快照缓存（2026-11-22，方案 B，用户批准）

**为什么**：50k×2 组浏览在缓存命中后仍 340 ms，剖析（perf §11.8）显示成本在"为 25k 个组定序"：
物化可见集 62 ms + `GROUP BY` 116 ms + 回表/窗口/排序 205 ms。反连接（6.2×、完整形状超时）
与窗口（+6–16%）都被实测否决；能降到毫秒级的只有"把有序代表 id 列表本身缓存起来"。

### 11.1 缓存什么

对同一个键（与 §10.2 完全一致），额外缓存**有序代表 id 列表**：

```
ids       []ModelID      // 按 (updated_at DESC, id ASC) 排好的代表版本，25k 组 ≈ 200 KB
counts    []int32        // 每个代表的 versionCount（可见版本数）
offsets   map[cursorKey]int  // 只需支持"按游标定位"，实现见 11.3
```

- **只缓存 id 与计数，不缓存行**：命中时按 id 取行，且**仍带可见性谓词**（51 行的 join 很便宜），
  因此即使快照偏旧也不会泄露不可见内容（纵深防御，不依赖代次一定正确）。
- 容量单独限制：`IdSnapshotSize`（默认 8 份）/ `IdSnapshotMaxBytes`（默认 4 MiB），LRU。

### 11.2 命中路径

1. 从快照按游标定位起始下标（11.3）；
2. 取 50（+1）个 id；
3. `WHERE m.id IN (…) AND <可见性>` 回表取整行（顺序按快照顺序重排）；
4. `TotalEstimate = len(ids)`；`versionCount` 取快照里的 counts。

任何一步发现取回的行数少于预期（有 id 已不可见/被删）→ **视为快照失效**：删除该条目并回源整查
（保守但正确；说明代次/可见性出现未覆盖的变化）。

### 11.3 游标与下标

- 游标格式增加一个可选字段 `offset`（不透明，客户端无感），由发游标的一侧写入；
- 命中时：若游标带 `offset` 且 `(updated_at,id)` 与快照中该下标的行一致 → 直接用；
  否则在快照里线性定位（25k 次比较 ≈ 微秒级，只在异常路径发生）；
- 未命中时：整查后**顺带**计算游标对应的下标（同一次遍历），写进快照与响应。

### 11.4 失效

与 §10.3 完全一致（键含两次代次 + TTL + LRU）。另加：**行数不匹配即失效**（11.2 第 4 步）。

### 11.5 验收

- 命中路径开销：50k×2 组浏览 p95 目标 **≤ 50 ms**（列表 51 行回表 + 内存切片）；
- 语义等价：同一数据集上，命中路径与回源路径返回的 `Items`（顺序、内容）、`TotalEstimate`、
  `versionCount` **逐字段相等**；深翻页（`page_100`）与"游标越界"行为一致；
- 安全：把一个代表版本改为不可见（挂受限标签）后，即使快照未过期，命中路径**也不返回该行**
  （行数不匹配 → 失效回源），并有用例钉住；
- 内存：8 份 25k 组快照的实测字节数与上限断言。

## 12. stale-while-revalidate（2026-11-23，用户批准）

**动机**：快照命中已到毫秒级，但**过期后的第一个请求**要付整份重建（50k×2 ≈ 443 ms），
且 TTL 到期会让这类尖峰周期性出现。SWR 把"重建"从请求路径挪到后台：过期请求**先返回旧快照**，
同时触发一次后台刷新。

### 12.1 适用边界（安全）

- **只对"同键过期"生效**：键相同意味着两个代次都没变——可见性判定不变，快照里的 id 仍是合法可见集
  （行内容仍实时取，且取回行数不足即判失效，见 §11.2）。
- **代次变化不走 SWR**：键变了就没有"旧键快照"可用（这是有意的——代次变化正是"东西变了"的信号，
  必须同步拿新结果）。
- **陈旧上限**：超过 `TTL × StaleMaxFactor`（默认 5×，即 30s TTL 下最多陈旧 150s）仍强制同步重建，
  避免后台连续失败时无限期返回旧数据。

### 12.2 语义细节

- 旧快照里若出现"取回行数不足"（有人绕过代次改了可见性）→ **本次仍按现有规则判失效并回源**，
  同时把该条目从缓存删除，让下一次请求同步重建。
- 后台刷新失败（DB 抖动）：只记 `backgroundErrors` 与日志，**不影响**当前响应；
  下一次请求若仍在陈旧上限内继续返回旧快照，超过上限则同步重建。
- 后台刷新与同步重建**共用同一个**"构建快照 + 分面"的函数（不写第二份逻辑），
  并用已有的按键单飞保证"同时只有一个刷新在跑"。

### 12.3 可观测

`CacheStats` 增加 `staleServed`、`backgroundRefreshes`、`backgroundErrors`；`ymm doctor` 输出。

### 12.4 验收

- 过期（TTL 到期）后首个请求：**响应延迟回到命中水平**，且 `staleServed` +1、后台刷新恰好 1 次；
- 刷新完成后下一次请求返回**新数字**（与同步重建结果逐字段相等）；
- 后台失败：响应仍返回旧快照、`backgroundErrors` +1，后续请求不再重复触发（单飞）；
- 超过陈旧上限：同步重建（延迟回到 miss 水平）且 `staleServed` 不增；
- 代次变化：**不**走 SWR（`staleServed` 不增、拿到新结果）；
- 既有安全用例（代表版本被挡但代次未变）必须继续通过。
