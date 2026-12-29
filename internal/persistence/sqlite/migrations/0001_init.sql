-- 0001_init.sql — YSMCloset 初始 schema（M1 冻结版）
--
-- 约定：
--   * 所有时间戳为 UTC 微秒整数（INTEGER），便于游标比较与跨平台一致。
--   * 所有 ID 为不透明 TEXT；路径与文件哈希都不是模型 ID（设计稿 §4.1）。
--   * 受控标签（受限标签 / 年龄分级）只能经审核用例修改，普通 PATCH 不触碰。
--   * 可见性只在 internal/persistence/sqlite/visibility.go 组装，上层不得自拼。

PRAGMA foreign_keys = ON;

CREATE TABLE schema_migrations (
    version    INTEGER PRIMARY KEY,
    applied_at INTEGER NOT NULL
);

-- 代次计数器：游标与 SSE 失效判断依赖它；与业务变更同事务递增。
CREATE TABLE settings (
    key   TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
INSERT INTO settings (key, value) VALUES ('policy_epoch', 1), ('catalog_epoch', 1);

CREATE TABLE roots (
    id         TEXT PRIMARY KEY,
    path       TEXT NOT NULL UNIQUE,
    label      TEXT NOT NULL DEFAULT '',
    enabled    INTEGER NOT NULL DEFAULT 1,
    created_at INTEGER NOT NULL
);

CREATE TABLE sources (
    id              TEXT PRIMARY KEY,
    root_id         TEXT NOT NULL REFERENCES roots(id) ON DELETE CASCADE,
    rel_path        TEXT NOT NULL,
    file_kind       TEXT NOT NULL,
    size_bytes      INTEGER NOT NULL DEFAULT 0,
    mtime_ns        INTEGER NOT NULL DEFAULT 0,
    content_digest  TEXT NOT NULL DEFAULT '',
    generation      INTEGER NOT NULL DEFAULT 0,
    status          TEXT NOT NULL,
    scan_generation INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (root_id, rel_path)
);
CREATE INDEX idx_sources_root ON sources(root_id, status);

CREATE TABLE models (
    id                    TEXT PRIMARY KEY,
    source_id             TEXT NOT NULL UNIQUE REFERENCES sources(id) ON DELETE CASCADE,
    display_name          TEXT NOT NULL DEFAULT '',
    search_key            TEXT NOT NULL DEFAULT '',
    state                 TEXT NOT NULL,
    published_revision_id TEXT REFERENCES model_revisions(id) ON DELETE SET NULL,
    candidate_revision_id TEXT,
    row_version           INTEGER NOT NULL DEFAULT 1,
    created_at            INTEGER NOT NULL,
    updated_at            INTEGER NOT NULL
);
CREATE INDEX idx_models_state_updated ON models(state, updated_at DESC, id ASC);

CREATE TABLE model_revisions (
    id             TEXT PRIMARY KEY,
    model_id       TEXT NOT NULL REFERENCES models(id) ON DELETE CASCADE,
    generation     INTEGER NOT NULL,
    input_digest   TEXT NOT NULL,
    format_family  TEXT NOT NULL DEFAULT '',
    format_version TEXT NOT NULL DEFAULT '',
    version_bucket TEXT NOT NULL DEFAULT '',
    capabilities   TEXT NOT NULL DEFAULT '{}',
    probe_evidence TEXT NOT NULL DEFAULT '{}',
    diagnostics    TEXT NOT NULL DEFAULT '[]',
    ir_digest      TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    published_at   INTEGER,
    UNIQUE (model_id, generation)
);

CREATE TABLE tags (
    id         TEXT PRIMARY KEY,
    type       TEXT NOT NULL,
    name       TEXT NOT NULL,
    canonical  TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    UNIQUE (type, canonical)
);

CREATE TABLE tag_aliases (
    alias     TEXT NOT NULL,
    type      TEXT NOT NULL,
    tag_id    TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    canonical TEXT NOT NULL,
    PRIMARY KEY (type, alias)
);

CREATE TABLE model_tags (
    model_id TEXT NOT NULL REFERENCES models(id) ON DELETE CASCADE,
    tag_id   TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (model_id, tag_id)
);
CREATE INDEX idx_model_tags_tag ON model_tags(tag_id, model_id);

CREATE TABLE groups (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    created_at INTEGER NOT NULL
);

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    role          TEXT NOT NULL,
    active        INTEGER NOT NULL DEFAULT 1,
    row_version   INTEGER NOT NULL DEFAULT 1,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);

CREATE TABLE memberships (
    user_id  TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, group_id)
);
CREATE INDEX idx_memberships_group ON memberships(group_id, user_id);

CREATE TABLE sessions (
    token_hash   BLOB PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL
);
CREATE INDEX idx_sessions_expires ON sessions(expires_at);
CREATE INDEX idx_sessions_user ON sessions(user_id);

-- 受限标签策略：存在 tag_policies 行即为受限标签。
-- 空允许组集合 ⇒ 该标签对所有人都不可读（设计稿 §4.1/§4.2）。
CREATE TABLE tag_policies (
    tag_id     TEXT PRIMARY KEY REFERENCES tags(id) ON DELETE CASCADE,
    updated_at INTEGER NOT NULL
);

CREATE TABLE tag_policy_groups (
    tag_id   TEXT NOT NULL REFERENCES tag_policies(tag_id) ON DELETE CASCADE,
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (tag_id, group_id)
);

CREATE TABLE jobs (
    id               TEXT PRIMARY KEY,
    kind             TEXT NOT NULL,
    dedupe_key       TEXT NOT NULL DEFAULT '',
    state            TEXT NOT NULL,
    attempts         INTEGER NOT NULL DEFAULT 0,
    lease_owner      TEXT NOT NULL DEFAULT '',
    lease_expires_at INTEGER,
    payload          TEXT NOT NULL DEFAULT '',
    last_error       TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL,
    finished_at      INTEGER
);
CREATE UNIQUE INDEX idx_jobs_dedupe_active
    ON jobs(dedupe_key) WHERE state IN ('queued', 'running') AND dedupe_key <> '';
CREATE INDEX idx_jobs_state_lease ON jobs(state, lease_expires_at);

CREATE TABLE preview_artifacts (
    id          TEXT PRIMARY KEY,
    revision_id TEXT NOT NULL REFERENCES model_revisions(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL,
    media_type  TEXT NOT NULL,
    size_bytes  INTEGER NOT NULL,
    digest      TEXT NOT NULL,
    rel_path    TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    UNIQUE (revision_id, kind, digest)
);

CREATE TABLE audit_events (
    id            TEXT PRIMARY KEY,
    actor_user_id TEXT NOT NULL DEFAULT '',
    action        TEXT NOT NULL,
    object_type   TEXT NOT NULL,
    object_id     TEXT NOT NULL,
    detail        TEXT NOT NULL DEFAULT '',
    at            INTEGER NOT NULL
);
CREATE INDEX idx_audit_at ON audit_events(at DESC);
CREATE INDEX idx_audit_object ON audit_events(object_type, object_id, at DESC);

-- FTS5：自行维护内容副本（非 external content），以便普通 INSERT/DELETE 同步。
-- rowid 与 models.rowid 对齐；CJK 走字面子串分支，不依赖分词（设计稿 §4.1）。
CREATE VIRTUAL TABLE models_fts USING fts5(
    name,
    body,
    tokenize = "unicode61 remove_diacritics 2"
);
