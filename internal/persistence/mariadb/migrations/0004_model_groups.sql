-- 0004_model_groups.sql — 模型版本组（ADR 0003）与逐根下载开关
--
-- 组只是「展示与选择层」：标签、可见性、审核与发布状态仍在 models 上（按版本判定），
-- 组永不扩大可见范围（ADR 0003 §2、设计稿 §2.1）。
--
-- 约束与写法（与 0001..0003 一致）：
--   * 只建表、只加列，不写业务数据；历史数据由启动时的幂等回填处理（设计稿 §3.3）。
--   * MariaDB 的 DDL 隐式提交，迁移正文与版本记录不可能同事务，因此每条 DDL 都写成
--     幂等形式（IF NOT EXISTS / DROP IF EXISTS），中途失败后的重跑仍收敛。
--   * 新列一律 NOT NULL + 默认值：ALTER 时既有行自动取默认值，历史数据行为不变
--     （group_id 例外：NULL 表示「回填之前的未分组」，回填按 group_id IS NULL 过滤）。
--   * 时间戳沿用全库口径：UTC 微秒整数（BIGINT），不用 DATETIME
--     （否则本库出现第二套时间编码，且 DATETIME(3) 会把微秒截到毫秒）。
--
-- 长组键（VARCHAR(255)）无法直接建唯一索引的通用做法：SHA2 生成列承载 UNIQUE。
-- 生成列不能声明 NOT NULL（MariaDB 语法限制），但 group_key 本身 NOT NULL，
-- 因此哈希永远有值，唯一约束仍然成立。

CREATE TABLE IF NOT EXISTS model_groups (
    id             VARCHAR(40)  NOT NULL PRIMARY KEY,
    group_key      VARCHAR(255) NOT NULL,
    group_key_hash CHAR(64) AS (SHA2(group_key, 256)) PERSISTENT,
    title          VARCHAR(255) NOT NULL,
    manual         TINYINT(1)   NOT NULL DEFAULT 0,
    created_at     BIGINT       NOT NULL,
    UNIQUE KEY uk_model_groups_key (group_key_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- models 增列（设计稿 §3.2）：group_id 之外的列都有默认值，历史行不需要回填。
ALTER TABLE models
    ADD COLUMN IF NOT EXISTS group_id      VARCHAR(40)  NULL,
    ADD COLUMN IF NOT EXISTS version_label VARCHAR(32)  NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS version_sort  BIGINT       NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS notes         VARCHAR(1000) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS group_locked  TINYINT(1)   NOT NULL DEFAULT 0;

-- 组内取最高版本用：(group_id, version_sort) 的前缀也是外键可用的索引，
-- 因此先建这个键，再加外键约束，避免 InnoDB 额外造一条只在 group_id 上的索引。
ALTER TABLE models
    ADD KEY IF NOT EXISTS idx_models_group_version (group_id, version_sort);

-- 外键：group_id 只能指向真实存在的组（AssignGroup / AssignMembers 先 Ensure 再写）。
-- 组被删除时成员退回「未分组」而不是级联删除版本（组的生命周期不应吞掉资产记录）。
ALTER TABLE models DROP FOREIGN KEY IF EXISTS fk_models_group;
ALTER TABLE models
    ADD CONSTRAINT fk_models_group
    FOREIGN KEY (group_id) REFERENCES model_groups (id) ON DELETE SET NULL;

-- 逐根的下载开关（设计稿 §3.2.1）：默认 1 = 不额外限制；
-- 真正的总开关是 YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD（默认关，见 app.Config.AllowPackageDownload）。
ALTER TABLE roots
    ADD COLUMN IF NOT EXISTS download_enabled TINYINT(1) NOT NULL DEFAULT 1;
