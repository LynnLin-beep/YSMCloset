-- 0008_model_group_head.sql — 物化组头（设计稿 §14）
--
-- 与 MariaDB 侧 0006_model_group_head.sql 是**同一份语义**、不同方言：
--   * is_group_head       该行是全组 (version_sort DESC, updated_at DESC, id ASC) 的第一名，
--                         未分组行自成一组恒为 1；
--   * group_version_count 该行所在组的全局版本数（未分组为 1）。
-- 两列都只描述"版本高低"，与可见性无关（ACL 收敛由读路径的回退集负责，见 §14.2）。
--
-- 方言差异：组键拼接用 'model:' || id（MariaDB 用 CONCAT）；回填用 UPDATE … FROM
-- （SQLite 3.33+ 的写法，modernc.org/sqlite v1.62 支持），比相关子查询少一遍全表探测。
-- 语义与 MariaDB 的派生表 JOIN 逐行等价：同一次窗口计算同时给出 rn 与 cnt。
--
-- SQLite 的迁移正文与版本记录在同一事务里（见 migrate.go），因此本文件不需要幂等写法；
-- 但回填本身仍是幂等的——重跑得到同样的 (is_group_head, group_version_count)。

-- 默认值取 (1, 1) 而不是 (0, 0)：这两列的"零状态"就是**未分组**（自成一组、恒为头、
-- 计数 1），默认值必须等于"最常见的正确值"。取 0/0 时，任何没写这两列的插入
-- （旧二进制、运维脚本、测试批量灌数据）都会得到一行"既不是头也不在回退集里"的行，
-- 于是从列表里静默消失——legacy 行回填用例（TestMigration0006DefaultsForLegacyRows）正是
-- 这条的形状。带组的历史行由下面的回填修正。
ALTER TABLE models ADD COLUMN is_group_head INTEGER NOT NULL DEFAULT 1;
ALTER TABLE models ADD COLUMN group_version_count INTEGER NOT NULL DEFAULT 1;

-- §14.1 要求的 (is_group_head, updated_at, id) 前缀 + 两列覆盖列：
--   group_version_count —— 快照必须的列（versionCount 的来源）；
--   group_id           —— 回退集 H 非空时用来"按组丢弃主查询的行"。
-- 覆盖列写进同一个键而不是另建：25k 行扫描若不覆盖就要 25k 次主键回表
-- （50k×2 实测 55-62 ms vs 16-20 ms）。前缀语义与原要求一致。
CREATE INDEX idx_models_group_head
    ON models (is_group_head, updated_at, id, group_version_count, group_id);

-- 回填（纯 SQL）。平局规则与 collapsedGroupsSQL 的打包键一致：
-- version_sort 最大 → updated_at 最新 → id 最小。
UPDATE models
   SET is_group_head = (d.rn = 1),
       group_version_count = d.cnt
  FROM (SELECT id,
               ROW_NUMBER() OVER (
                   PARTITION BY COALESCE(group_id, 'model:' || id)
                   ORDER BY version_sort DESC, updated_at DESC, id ASC) AS rn,
               COUNT(*) OVER (
                   PARTITION BY COALESCE(group_id, 'model:' || id)) AS cnt
          FROM models) d
 WHERE d.id = models.id;

-- sources(status) 上的索引：回退集 H 的"来源失效"分支按 status 取来源集合
-- （`FROM sources s JOIN models m ON m.source_id = s.id WHERE s.status <> 'active'`）。
-- 没有它时该分支要全扫 sources（50k 行量级），而这笔钱在"头被 ACL 挡住"的库上
-- 每条请求都要付。MariaDB 侧同一条索引实测 45.8 ms → 0.4 ms。
CREATE INDEX IF NOT EXISTS idx_sources_status ON sources (status);
