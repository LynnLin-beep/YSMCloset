-- 0001_init.sql — YSMCloset MariaDB 初始 schema（与 sqlite 0001..0004 合并后的等价物）
--
-- 方言约定（见 internal/persistence/mariadb/db.go 的包注释）：
--   * utf8mb4 / utf8mb4_bin：大小写敏感 + 二进制比较；归一由 internal/textnorm 统一做，
--     数据库层不再做大小写/重音折叠，避免两处归一不一致。
--   * 时间戳一律 UTC 微秒整数（BIGINT），沿用 sqlite 的 micro/fromMicro 语义。
--   * 没有 FTS5：检索走 model_terms 词元表（整词 + 1-gram + 2-gram），不用 FULLTEXT/ngram。
--   * 长文本唯一键（root.path / sources.rel_path）用 SHA2 生成列做 UNIQUE。
--   * 作业去重不能用部分唯一索引：用 PERSISTENT 生成列 dedupe_active + UNIQUE。
--   * 外键：models.published_revision_id ↔ model_revisions 是环，先建表再 ALTER 加约束。

-- 代次计数器：游标与 SSE 失效判断依赖它；与业务变更同事务递增。
CREATE TABLE IF NOT EXISTS settings (
    setting_key VARCHAR(64) NOT NULL PRIMARY KEY,
    value       BIGINT      NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT INTO settings (setting_key, value) VALUES ('policy_epoch', 1), ('catalog_epoch', 1)
    ON DUPLICATE KEY UPDATE setting_key = setting_key;

-- 可信根目录。path 可达 1024 字符，无法直接建唯一索引，改用 SHA2 生成列。
CREATE TABLE IF NOT EXISTS roots (
    id         VARCHAR(64)   NOT NULL PRIMARY KEY,
    path       VARCHAR(1024) NOT NULL,
    label      VARCHAR(255)  NOT NULL DEFAULT '',
    enabled    TINYINT       NOT NULL DEFAULT 1,
    trusted    TINYINT       NOT NULL DEFAULT 0,
    created_at BIGINT        NOT NULL,
    path_hash  BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(path, 256))) STORED,
    UNIQUE KEY uk_roots_path (path_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 来源：(root_id, rel_path) 唯一；rel_path 用 SHA2 生成列承载唯一约束。
CREATE TABLE IF NOT EXISTS sources (
    id              VARCHAR(64)  NOT NULL PRIMARY KEY,
    root_id         VARCHAR(64)  NOT NULL,
    rel_path        VARCHAR(768) NOT NULL,
    file_kind       VARCHAR(16)  NOT NULL,
    size_bytes      BIGINT       NOT NULL DEFAULT 0,
    mtime_ns        BIGINT       NOT NULL DEFAULT 0,
    content_digest  VARCHAR(128) NOT NULL DEFAULT '',
    generation      BIGINT       NOT NULL DEFAULT 0,
    status          VARCHAR(16)  NOT NULL,
    scan_generation BIGINT       NOT NULL DEFAULT 0,
    created_at      BIGINT       NOT NULL,
    updated_at      BIGINT       NOT NULL,
    rel_path_hash   BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(rel_path, 256))) STORED,
    UNIQUE KEY uk_sources_root_path (root_id, rel_path_hash),
    KEY idx_sources_root (root_id, status),
    CONSTRAINT fk_sources_root FOREIGN KEY (root_id) REFERENCES roots (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 模型目录。published_revision_id 的外键在 model_revisions 建好后补加（环）。
CREATE TABLE IF NOT EXISTS models (
    id                    VARCHAR(64)  NOT NULL PRIMARY KEY,
    source_id             VARCHAR(64)  NOT NULL,
    display_name          VARCHAR(512) NOT NULL DEFAULT '',
    search_key            VARCHAR(512) NOT NULL DEFAULT '',
    state                 VARCHAR(32)  NOT NULL,
    published_revision_id VARCHAR(64)  NULL,
    candidate_revision_id VARCHAR(64)  NULL,
    row_version           BIGINT       NOT NULL DEFAULT 1,
    created_at            BIGINT       NOT NULL,
    updated_at            BIGINT       NOT NULL,
    UNIQUE KEY uk_models_source (source_id),
    KEY idx_models_state_updated (state, updated_at DESC, id ASC),
    CONSTRAINT fk_models_source FOREIGN KEY (source_id) REFERENCES sources (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_revisions (
    id             VARCHAR(64)  NOT NULL PRIMARY KEY,
    model_id       VARCHAR(64)  NOT NULL,
    generation     BIGINT       NOT NULL,
    input_digest   VARCHAR(128) NOT NULL,
    format_family  VARCHAR(64)  NOT NULL DEFAULT '',
    format_version VARCHAR(64)  NOT NULL DEFAULT '',
    version_bucket VARCHAR(128) NOT NULL DEFAULT '',
    capabilities   TEXT         NOT NULL,
    probe_evidence TEXT         NOT NULL,
    diagnostics    TEXT         NOT NULL,
    ir_digest      VARCHAR(128) NOT NULL DEFAULT '',
    created_at     BIGINT       NOT NULL,
    published_at   BIGINT       NULL,
    UNIQUE KEY uk_rev_model_gen (model_id, generation),
    CONSTRAINT fk_rev_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 环回外键：models.published_revision_id → model_revisions.id（版本清理时置空指针）。
-- DDL 在 MariaDB 里是隐式提交的，迁移失败后重跑必须幂等，因此先 DROP IF EXISTS 再加约束。
ALTER TABLE models DROP FOREIGN KEY IF EXISTS fk_models_published_revision;
ALTER TABLE models
    ADD CONSTRAINT fk_models_published_revision
    FOREIGN KEY (published_revision_id) REFERENCES model_revisions (id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS tags (
    id         VARCHAR(64)  NOT NULL PRIMARY KEY,
    type       VARCHAR(32)  NOT NULL,
    name       VARCHAR(255) NOT NULL,
    canonical  VARCHAR(255) NOT NULL,
    created_at BIGINT       NOT NULL,
    UNIQUE KEY uk_tags_type_canonical (type, canonical)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS tag_aliases (
    alias     VARCHAR(255) NOT NULL,
    type      VARCHAR(32)  NOT NULL,
    tag_id    VARCHAR(64)  NOT NULL,
    canonical VARCHAR(255) NOT NULL,
    PRIMARY KEY (type, alias),
    KEY idx_tag_aliases_tag (tag_id),
    CONSTRAINT fk_tag_aliases_tag FOREIGN KEY (tag_id) REFERENCES tags (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS model_tags (
    model_id VARCHAR(64) NOT NULL,
    tag_id   VARCHAR(64) NOT NULL,
    PRIMARY KEY (model_id, tag_id),
    KEY idx_model_tags_tag (tag_id, model_id),
    CONSTRAINT fk_model_tags_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE,
    CONSTRAINT fk_model_tags_tag FOREIGN KEY (tag_id) REFERENCES tags (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 检索词元表：没有 FTS5，改为「整词 + 1-gram + 2-gram」，查询侧按词前缀 / 二元组匹配。
-- 只从「归一后的显示名」派生（与 sqlite 的 models_fts 只索引 display_name/search_key 等价）。
-- 标签走分面筛选，不进关键词索引（设计稿 §4.1）。详见 terms.go 顶部说明。
CREATE TABLE IF NOT EXISTS model_terms (
    model_id VARCHAR(64)  NOT NULL,
    term     VARCHAR(255) NOT NULL,
    PRIMARY KEY (model_id, term),
    KEY idx_model_terms_term (term, model_id),
    CONSTRAINT fk_model_terms_model FOREIGN KEY (model_id) REFERENCES models (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS user_groups (
    id         VARCHAR(64)  NOT NULL PRIMARY KEY,
    name       VARCHAR(128) NOT NULL,
    created_at BIGINT       NOT NULL,
    UNIQUE KEY uk_groups_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS users (
    id            VARCHAR(64)  NOT NULL PRIMARY KEY,
    username      VARCHAR(255) NOT NULL,
    password_hash VARCHAR(255) NOT NULL,
    role          VARCHAR(32)  NOT NULL,
    active        TINYINT      NOT NULL DEFAULT 1,
    row_version   BIGINT       NOT NULL DEFAULT 1,
    created_at    BIGINT       NOT NULL,
    updated_at    BIGINT       NOT NULL,
    UNIQUE KEY uk_users_username (username)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS memberships (
    user_id  VARCHAR(64) NOT NULL,
    group_id VARCHAR(64) NOT NULL,
    PRIMARY KEY (user_id, group_id),
    KEY idx_memberships_group (group_id, user_id),
    CONSTRAINT fk_memberships_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_memberships_group FOREIGN KEY (group_id) REFERENCES user_groups (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS sessions (
    token_hash   VARBINARY(64) NOT NULL PRIMARY KEY,
    user_id      VARCHAR(64)   NOT NULL,
    created_at   BIGINT        NOT NULL,
    expires_at   BIGINT        NOT NULL,
    last_seen_at BIGINT        NOT NULL,
    KEY idx_sessions_expires (expires_at),
    KEY idx_sessions_user (user_id),
    CONSTRAINT fk_sessions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 受限标签策略：存在 tag_policies 行即为受限标签；空允许组集合 ⇒ 对所有人不可读。
CREATE TABLE IF NOT EXISTS tag_policies (
    tag_id     VARCHAR(64) NOT NULL PRIMARY KEY,
    updated_at BIGINT      NOT NULL,
    CONSTRAINT fk_tag_policies_tag FOREIGN KEY (tag_id) REFERENCES tags (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS tag_policy_groups (
    tag_id   VARCHAR(64) NOT NULL,
    group_id VARCHAR(64) NOT NULL,
    PRIMARY KEY (tag_id, group_id),
    KEY idx_tag_policy_groups_group (group_id),
    CONSTRAINT fk_tag_policy_groups_policy FOREIGN KEY (tag_id) REFERENCES tag_policies (tag_id) ON DELETE CASCADE,
    CONSTRAINT fk_tag_policy_groups_group FOREIGN KEY (group_id) REFERENCES user_groups (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 作业队列。去重不能用部分唯一索引：dedupe_active 只在 queued/running 且键非空时取键值。
CREATE TABLE IF NOT EXISTS jobs (
    id               VARCHAR(64)  NOT NULL PRIMARY KEY,
    kind             VARCHAR(32)  NOT NULL,
    dedupe_key       VARCHAR(255) NOT NULL DEFAULT '',
    state            VARCHAR(32)  NOT NULL,
    attempts         BIGINT       NOT NULL DEFAULT 0,
    lease_owner      VARCHAR(255) NOT NULL DEFAULT '',
    lease_expires_at BIGINT       NULL,
    payload          TEXT         NOT NULL,
    last_error       TEXT         NOT NULL,
    created_at       BIGINT       NOT NULL,
    updated_at       BIGINT       NOT NULL,
    finished_at      BIGINT       NULL,
    dedupe_active    VARCHAR(255) GENERATED ALWAYS AS (
        IF(state IN ('queued', 'running') AND dedupe_key <> '', dedupe_key, NULL)
    ) PERSISTENT,
    UNIQUE KEY uk_jobs_dedupe_active (dedupe_active),
    -- 领取路径的两条索引：让「ORDER BY + LIMIT 1 FOR UPDATE SKIP LOCKED」能在索引上
    -- 找到第一行就停下，避免锁定读扫全表、把其他 worker 的候选行一起锁住。
    KEY idx_jobs_state_created (state, created_at, id),
    KEY idx_jobs_state_lease (state, lease_expires_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS preview_artifacts (
    id          VARCHAR(64)   NOT NULL PRIMARY KEY,
    revision_id VARCHAR(64)   NOT NULL,
    kind        VARCHAR(32)   NOT NULL,
    media_type  VARCHAR(128)  NOT NULL,
    size_bytes  BIGINT        NOT NULL,
    digest      VARCHAR(128)  NOT NULL,
    rel_path    VARCHAR(1024) NOT NULL,
    created_at  BIGINT        NOT NULL,
    UNIQUE KEY uk_artifacts_rev_kind_digest (revision_id, kind, digest),
    CONSTRAINT fk_artifacts_revision FOREIGN KEY (revision_id) REFERENCES model_revisions (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS audit_events (
    id            VARCHAR(64)  NOT NULL PRIMARY KEY,
    actor_user_id VARCHAR(64)  NOT NULL DEFAULT '',
    action        VARCHAR(128) NOT NULL,
    object_type   VARCHAR(64)  NOT NULL,
    object_id     VARCHAR(64)  NOT NULL,
    detail        TEXT         NOT NULL,
    at            BIGINT       NOT NULL,
    KEY idx_audit_at (at DESC),
    KEY idx_audit_object (object_type, object_id, at DESC)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 作者/管理员提供的伴随预览绑定（设计稿 §5.2）。
CREATE TABLE IF NOT EXISTS preview_bindings (
    id                 VARCHAR(64)  NOT NULL PRIMARY KEY,
    package_source_id  VARCHAR(64)  NOT NULL,
    plain_source_id    VARCHAR(64)  NOT NULL,
    package_digest     VARCHAR(128) NOT NULL,
    package_version    VARCHAR(64)  NOT NULL DEFAULT '',
    created_by         VARCHAR(64)  NOT NULL DEFAULT '',
    created_at         BIGINT       NOT NULL,
    invalidated_at     BIGINT       NULL,
    invalidated_reason VARCHAR(255) NOT NULL DEFAULT '',
    UNIQUE KEY uk_bindings_package (package_source_id),
    KEY idx_bindings_plain (plain_source_id),
    CONSTRAINT fk_bindings_package FOREIGN KEY (package_source_id) REFERENCES sources (id) ON DELETE CASCADE,
    CONSTRAINT fk_bindings_plain FOREIGN KEY (plain_source_id) REFERENCES sources (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
