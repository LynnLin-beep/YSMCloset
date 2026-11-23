-- 0006_model_group_head.sql — 物化组头（设计稿 §14）
--
-- 为什么要有这两列：收敛（每组只出一个代表版本）现算是"全扫可见集 + 按组聚合"，
-- 50k×2 实测 202 ms（§11/§14）。把"谁是代表""组内共几个版本"写进 models 之后，
-- 代表版本的读取变成一次索引扫描 + LIMIT（§14.2），这条路径才可能进 200 ms。
--
-- 口径（两列都是**全局**事实，与任何主体的可见性无关）：
--   is_group_head        该行是全组 (version_sort DESC, updated_at DESC, id ASC) 的第一名；
--                        未分组行（group_id IS NULL）自成一组，恒为 1；
--   group_version_count  该行所在组的全局版本数；未分组行为 1。
--
-- 为什么**不**把可见性掺进来：可见性按主体（受限标签 + 组）判定，一旦物化就变成
-- "按人不同的事实"，无法共享，也无法在写事务里维护。ACL 收敛由读路径的回退集 H
-- 负责（§14.2：头不可见时用「最高可见版本」当代表，计数用可见数）。这条分工是
-- 本设计的安全边界：物化列只描述"谁版本最高"，从不描述"谁能看见"。
--
-- 回填是**纯 SQL**（ROW_NUMBER/COUNT OVER PARTITION BY）：迁移只在 Open 里跑一次，
-- 50k 行一条集合更新即可，不需要 Go 侧分批。
--
-- 重跑安全（幂等）：整条 UPDATE 先用派生表**物化**出 (id, rn, cnt) 再回写，写入值只由
-- 该快照算出，重跑得到同样结果。这里的 JOIN 派生表写法也是 MariaDB 允许"更新一张表同时
-- 从它读"的标准形式（直接写成相关子查询会命中 ERROR 1093）。
--
-- DDL 一律幂等（IF NOT EXISTS）：MariaDB 的 DDL 隐式提交，迁移正文与版本记录不可能同事务，
-- 中途失败后的重跑必须仍收敛（与 0004 同一条约定）。

-- models 增列。默认值取 (1, 1) 而不是 (0, 0)：这两列的"零状态"就是**未分组**
-- （新行天然未分组、自成一组，恒为头、计数 1），而默认值必须等于"最常见的正确值"。
-- 反例（实测踩过）：默认 0/0 时，任何没写这两列的插入——旧二进制滚动升级期间的写入、
-- 运维脚本、测试里的批量灌数据——都会得到一个"既不是头也不在回退集里"的行，
-- 于是它从列表里**静默消失**（sqlite 侧 TestMigration0006DefaultsForLegacyRows 复现过）。
-- 已经带组的历史行由下面的回填修正（它的计数一般不是 1）。
ALTER TABLE models
    ADD COLUMN IF NOT EXISTS is_group_head       TINYINT(1) NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS group_version_count INT        NOT NULL DEFAULT 1;

-- 索引：列表与代表 id 快照的定序键 (updated_at DESC, id ASC) 以 is_group_head 为前导
-- （§14.1 要求的键），后面再带两列把这条查询做成**覆盖索引**：
--   group_version_count  −− 快照必须的列（versionCount 的来源）；
--   group_id            −− 回退集 H 非空时用来"按组丢弃主查询的行"。
-- 为什么把覆盖列写进同一个键而不是另建一个：25k 行的一次扫描若不走覆盖索引，就要
-- 25k 次主键回表（50k×2 实测 55-62 ms vs 16-20 ms）；多一个索引则要在每次组变化时多维护
-- 一棵树。覆盖列放在 (is_group_head, updated_at, id) 之后，前缀语义与原要求完全一致。
ALTER TABLE models
    ADD KEY IF NOT EXISTS idx_models_group_head
        (is_group_head, updated_at, id, group_version_count, group_id);

-- 回填（纯 SQL）。排序规则与 collapsedGroupsSQL 的打包键代表同一件事：
-- version_sort 最大 → updated_at 最新 → id 最小；平局取最小 id 与 §2.3 一致。
-- 未分组行用 CONCAT('model:', id) 当组键，与 domain.ModelSummary.GroupKey 的未分组约定一致。
UPDATE models m
  JOIN (SELECT w.id AS id, w.rn AS rn, w.cnt AS cnt
          FROM (SELECT id,
                       ROW_NUMBER() OVER (
                           PARTITION BY COALESCE(group_id, CONCAT('model:', id))
                           ORDER BY version_sort DESC, updated_at DESC, id ASC) AS rn,
                       COUNT(*) OVER (
                           PARTITION BY COALESCE(group_id, CONCAT('model:', id))) AS cnt
                  FROM models) w) d ON d.id = m.id
   SET m.is_group_head       = (d.rn = 1),
       m.group_version_count = d.cnt;

-- sources(status) 上的索引：回退集 H 的"来源失效"分支按 status 取来源集合
-- （`FROM sources s JOIN models m ON m.source_id = s.id WHERE s.status <> 'active'`）。
-- 没有这个索引时该分支要**全扫 sources**（50k 行 ≈ 45 ms/请求，即使一行都不匹配），
-- 而这笔钱在"头被 ACL 挡住"的库上每条请求都要付；加上后同一句 0.4 ms（同一库实测）。
-- 它同时也让"按状态清点来源"这类运维查询走索引，而不是又一次全表扫。
ALTER TABLE sources
    ADD KEY IF NOT EXISTS idx_sources_status (status);
