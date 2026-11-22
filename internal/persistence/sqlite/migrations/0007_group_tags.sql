-- 0007_group_tags.sql — 组级标签索引（model_group_tags）
--
-- 与 MariaDB 侧 0005_group_tags.sql 是**同一份语义**、不同方言（表名/列名/主键完全一致）：
-- 分面/联想的计数口径是「加上这个筛选会得到多少个组」，组标签集是低频写、高频读的
-- 派生数据，物化成一张表后读路径不再每请求把可见集物化再按组键去重
-- （20k 有组库实测：现算 251.3 ms/p95 412.9 ms → 索引路径回到改前水平，见 round 13-A2 §5）。
--
-- 为什么键是 group_key 而不是 group_id：未分组的模型没有 group_id（NULL），但它们在
-- 分面里同样"自成一组"（组键 `model:<id>`，见 search.go 的 groupKeyExpr）。用 group_key
-- 一张表覆盖两种键，读路径只有一条 `JOIN … ON gt.group_key = v.group_key`；
-- 而 group_key 就是收敛用的那个键，"分面数出来的组"与"列表收敛出来的行"不可能分叉。
--
-- 方言差异（形状不同、语义相同）：
--   * SQLite 的 TEXT 没有索引前缀限制，主键可以直接是 (group_key, tag_id)，
--     不需要 model_groups 那样的 SHA2 生成列；
--   * 布尔/时间戳在这里都不出现——本表只有两个不透明字符串，没有类型编码问题。
--
-- 幂等：SQLite 的迁移正文与版本记录在同一事务里（见 migrate.go 的 applyMigration），
-- 严格来说不需要幂等形式。但本迁移仍然写成可重跑（CREATE … IF NOT EXISTS + INSERT
-- OR IGNORE）：回填是"从数据算出来"的纯函数，重跑一次的结果与第一次相同，
-- 这正是测试 TestGroupTagsMigrationBackfill 直接重跑正文所验证的契约。

CREATE TABLE IF NOT EXISTS model_group_tags (
    -- 显式 NOT NULL：SQLite 只在 INTEGER PRIMARY KEY 上隐含非空，TEXT 主键允许写 NULL
    -- （那不是"唯一约束失败"而是"多行 NULL 主键"，与 MariaDB 的 NOT NULL 语义不一致）。
    group_key TEXT NOT NULL,
    tag_id    TEXT NOT NULL,
    PRIMARY KEY (group_key, tag_id)
);

-- 反向查（某个标签分布在哪些组）用；正向"按组取全部标签"由主键前缀承担。
CREATE INDEX IF NOT EXISTS idx_group_tags_tag ON model_group_tags (tag_id);

-- 回填：从现有数据算出「每个组键的标签并集」。
-- 同组多版本在这里被 DISTINCT 折成一行——这正是读路径每请求省下的那次去重。
-- 回填只覆盖"迁移这一刻"的数据；此后由 PatchMetadata / AssignGroup / AssignMembers
-- 与标签合并/删除维护（同一事务内，见 group_tags.go 顶部）。
-- INSERT OR IGNORE 让重跑不回冲突：主键已经存在的 (组键, 标签) 对就是"已经算对了"。
INSERT OR IGNORE INTO model_group_tags (group_key, tag_id)
SELECT DISTINCT COALESCE(m.group_id, 'model:' || m.id), mt.tag_id
  FROM model_tags mt
  JOIN models m ON m.id = mt.model_id;
