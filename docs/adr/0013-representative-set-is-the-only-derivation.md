# ADR 0013：检索读路径只允许推导一次"可见代表集合"

- 状态：已采纳（2026-12-11）
- 相关：ADR 0003（组收敛）、ADR 0008（补正比例阈值）、设计稿 §10/§11/§13/§14

## 背景

检索一次请求需要三样东西：**列表页**（代表版本行）、**总数**（组数）、**分面**（每个标签
有多少个可见组挂着它）。三者的定义都落在同一份派生表上——"可见代表集合"：每组一个可见
版本（`version_sort DESC, updated_at DESC, id ASC` 中按可见性裁剪后的最大值）。

但实现上，"这份集合"曾各自推导：

- 列表与代表 id 快照：`collapsedGroupsSQL` → 后来改成物化组头 `is_group_head`（§14）；
- 分面：仍用 `collapsedGroupsSQL`（`facetGroupCounts` 的 `visibleSetSQL`）；
- 联想（suggest）：也用 `collapsedGroupsSQL`（`IN (SELECT v.id FROM …)`）。

后果是**同样的收敛被算了好几遍**。50,000 模型 / 25,000 组 / 256,561 条 `model_tags`
（`ysmcloset-bench gen -models 50000 -seed 42`）上实测：

| 形态 | 耗时 |
|---|---:|
| `collapsedGroupsSQL`（一次收敛） | 407 ms |
| 分面（`visibleSetSQL` + 分组聚合） | 542 ms |
| 联想（`IN (SELECT …)` + 前缀） | 596 ms |
| 物化代表 id（`is_group_head` + 补正） | 30 ms |
| 分面（代表 id 单遍 + `FacetCountsForModels`） | 108 ms |
| 联想（可见头 + 前缀命中组补正） | 40 ms |

而物化列 `is_group_head` 早就在写路径维护（§14.2），补正集 H 也早就算出来了——**昂贵的
那几遍是纯粹的白工**。

## 决策

1. **一个请求最多推导一次"可见代表集合"这一语义**：列表、总数、分面、联想都必须从
   `is_group_head` + 补正集 H（`resolveGroupHeads` / `correctedGroupHeads`）出发，
   **不允许**再出现 `GROUP BY v.gk` 形态的全量收敛。
2. `collapsedGroupsSQL` 保留，但只用于三种情况：`YSMCLOSET_GROUP_HEAD=0` 的退化、
   回退集过大（ADR 0008 的 `exceeded`）、以及**对照预言机**（等价性用例）。
3. 分面的"单遍"实现放在适配器里（`facetsFromRepresentatives`），与 app 层 `facetsFor`
   同一形状（代表 id → `FacetCountsForModels` → `MergeFacetCounts`）：两层各自持有
   缓存，不能共用对象，但**必须共用形状**（否则冷/热两条路径的数字会分叉）。
4. 联想只补正"**前缀命中的标签挂在其中的组**"：某组只有在它的代表身上挂着该前缀标签时
   才影响数字，这类组必然出现在"持有前缀标签的组"集合里，可以先用一条轻查询收窄
   （50k 实测 735 组 → 命中组后补正 34 ms → 2 ms 量级）。
5. 适用条件刻意收窄：分面的代表集合路径**只用于无关键词、无筛选**的请求。关键词查询下
   可见集被词元条件剪小，原 SQL 只要 10–30 ms，而代表集合要先取整份列表（108 ms）——
   那会把 `kw_*` 用例从 62 ms 拖到 82 ms，属于"优化了错的形态"。

## 证据

- 等价性：`TestSuggestMaterializedMatchesCollapsed`（联想，10 组前缀×类型组合，现算当
  预言机逐字段比较）、`assertSamePaths`（列表/总数/分面，覆盖筛选/受限标签/多版本 spec）、
  `TestMaterializedHeadMatchesCollapsed`（代表 id 快照）。
- 形状：`TestGroupHeadReadPathShape`（读路径不得出现 `GROUP BY v.gk`）、
  `TestSuggestSkipsCollapseWithoutGroups`（有组库按组计数、无组库不白付聚合）。
- 基线数字与命令：`docs/compat/perf-baseline.md` §12（`ysmcloset-bench run` / `ysmcloset-bench sql` /
  `BenchmarkSearchVisible50k` / `BenchmarkFacets50k`）。

## 后果与边界

- 冷请求（每个 `(代次, 可见性签名, 筛选组合)` 一次）：分面 542 → 108 ms、联想 596 → 40 ms、
  整条 `SearchVisible` 640 → 120 ms；热请求不变（命中仍 ~4 ms）。
- **精确分面的地板是 ~47 ms**：那是扫完 256,561 条 `model_tags` 并按 `tag_id` 分组的纯索引
  扫描成本。要再往下只能"预计算计数"，而计数依赖主体可见性（受限标签），全局预计算必然
  不精确；按主体预计算则是另一套物化 + 漂移检测，收益只落在"每代次首个请求"上。**不做**，
  记在这里（不精确的计数等于降级产品质量）。
- 联想的前缀计数地板是 ~16 ms（`tags`→`model_tags`→`models`→`sources` 四跳，1.5k 命中行）。
  它与库规模基本无关：500k 库上当前实现约 6 s，新实现在同量级（+行数增长）。
