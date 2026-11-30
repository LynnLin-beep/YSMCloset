-- 0007_models_head_desc.sql —— 给「组头定序」加一个降序索引（2026-11-30）
--
-- 症状：写后重建（与每次未命中的列表页）里有一条带 `ORDER BY updated_at DESC, id ASC`
-- 的组头查询（`resolveGroupHeads` 的 limit>0 分支：只取 limit+|H| 行，用来定位分页窗口）。
-- 50k×2 实测这条 SQL **18.5–32.8 ms**，而它只需要 251 行——因为定序方向是混合的
-- （updated_at 降序、id 升序），`idx_models_group_head (is_group_head, updated_at, id, ...)`
-- 的物理顺序是 (ASC, ASC)：正扫给 (DESC, DESC)、反扫给 (ASC, DESC)，**给不出**
-- (DESC, ASC)，于是 MariaDB 只能把 25,000 行全部取出来 filesort。
--
-- 修法：再建一棵**降序**索引，把混合定序变成索引的物理顺序（MariaDB 10.8+ 支持 DESC 键）。
-- 同一批数据实测（`SHOW PROFILES`，同一条 SQL、同一份数据）：
--
--   FORCE INDEX (idx_models_group_head)  18.5–32.8 ms（filesort 25k 行）
--   FORCE INDEX (idx_models_head_desc)    0.33–0.47 ms（索引序取 251 行即止，Using index）
--
-- 写后重建端到端（`writelab`：改标签 → 立刻检索，n=10）：197 → **172–175 ms p50**。
--
-- 为什么不由 0006 那棵索引的列序解决：混合定序是**方向**问题，不是列序问题；
-- 列序再调也造不出 (DESC, ASC)。MySQL 8 与 MariaDB 的降序索引实现不同（MySQL 8 走
-- 真正的物理降序，MariaDB 10.8+ 也支持），本项目锁定的 MariaDB 10.11 两者都可用。
--
-- 代价：`models` 多一棵二级索引。组头变化/更新时间变化时多维护一棵树；50,000 行的
-- 建索引实测 < 1 s（50 万行按线性外推约 5–10 s，**未实测**）。
ALTER TABLE models
    ADD KEY IF NOT EXISTS idx_models_head_desc
        (is_group_head, updated_at DESC, id ASC, group_version_count);
