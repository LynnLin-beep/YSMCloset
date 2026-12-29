-- 0006_model_groups.sql — 模型版本组（ADR 0003）与逐根下载开关
--
-- 与 MariaDB 侧 0004_model_groups.sql 是**同一份语义**、不同方言（设计稿 §3.1/§3.2/§3.3）：
--   * 组只做展示收敛与选择入口，永不下放权限——标签、可见性、审核、发布状态仍在
--     models（按版本）上判定，组不扩大任何主体的可见范围；
--   * 只建表、只加列，不写业务数据；历史数据由启动时的幂等回填处理（设计稿 §3.3）。
--
-- 方言差异（为什么形状不同、语义相同）：
--   * MariaDB 的 group_key 是 VARCHAR(255)，索引前缀限制使长键不能直接 UNIQUE，
--     所以那份 DDL 用一个 SHA2 生成列承载唯一键。SQLite 的 TEXT 没有这个限制，
--     group_key 本身可以直接 UNIQUE —— 少一列生成列，唯一性语义完全一致；
--     因此本适配器**没有** byKey 的哈希查询分支（见 groups.go 的 byKey）。
--   * 时间戳沿用全库口径：UTC 微秒整数（INTEGER），不用 TEXT/DATETIME；
--     与 micro()/fromMicro() 编解码一致，跨后端可比。
--   * 布尔列用 INTEGER 0/1（与 roots.enabled / trusted 同形）。
--
-- 迁移本身不需要 IF NOT EXISTS：SQLite 的迁移版本记录与迁移正文在同一事务里
-- （见 migrate.go 的 applyMigration），失败即整体回滚，不存在"执行了一半"的状态。

CREATE TABLE model_groups (
    -- 显式 NOT NULL：SQLite 只在 INTEGER PRIMARY KEY 上隐含非空，TEXT 主键允许写入 NULL
    -- （那不是"唯一约束失败"而是"多行 NULL 主键"，与 MariaDB 的 NOT NULL 语义不一致）。
    id         TEXT    NOT NULL PRIMARY KEY,
    group_key  TEXT    NOT NULL UNIQUE,
    title      TEXT    NOT NULL,
    manual     INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
);

-- models 增列（设计稿 §3.2）：除 group_id 外都有默认值，历史行不需要回填。
-- group_id 允许为 NULL = 「未分组」（回填之前的暂态、或调用方明确解除归属）。
-- SQLite 要求带 REFERENCES 的新列默认值为 NULL，group_id 正合适。
ALTER TABLE models ADD COLUMN group_id TEXT REFERENCES model_groups (id) ON DELETE SET NULL;
ALTER TABLE models ADD COLUMN version_label TEXT NOT NULL DEFAULT '';
ALTER TABLE models ADD COLUMN version_sort INTEGER NOT NULL DEFAULT 0;
ALTER TABLE models ADD COLUMN notes TEXT NOT NULL DEFAULT '';
ALTER TABLE models ADD COLUMN group_locked INTEGER NOT NULL DEFAULT 0;

-- 组内取最高版本（以及 Members 的组内顺序）用：(group_id, version_sort)。
-- SQLite 的索引可以双向扫，因此升序索引同时服务 version_sort DESC。
CREATE INDEX idx_models_group_version ON models (group_id, version_sort);

-- 逐根的下载开关（设计稿 §3.2.1）：默认 1 = 不额外限制；
-- 真正的总开关是 YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD（默认关，见 app.Config.AllowPackageDownload）。
ALTER TABLE roots ADD COLUMN download_enabled INTEGER NOT NULL DEFAULT 1;
