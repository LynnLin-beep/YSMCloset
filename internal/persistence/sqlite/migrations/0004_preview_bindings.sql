-- 0004_preview_bindings.sql — 作者/管理员提供的伴随预览绑定
--
-- 设计稿 §5.2：受保护或不可解码的原包可以绑定一个**明文预览源**；
-- 绑定必须锁到原包的确切内容摘要与版本，原包内容变化即失效。
-- 约束：
--   * 一个原包来源最多一个有效绑定（UNIQUE package_source_id）。
--   * package_digest 必须等于绑定时的 source.content_digest；不一致即失效。
--   * 绑定不赋予新的读取权：预览源仍需自身可见性通过，原包仍按 index-only 展示。
CREATE TABLE preview_bindings (
    id                 TEXT PRIMARY KEY,
    package_source_id  TEXT NOT NULL UNIQUE REFERENCES sources(id) ON DELETE CASCADE,
    plain_source_id    TEXT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    package_digest     TEXT NOT NULL,
    package_version    TEXT NOT NULL DEFAULT '',
    created_by         TEXT NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL,
    invalidated_at     INTEGER,
    invalidated_reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_bindings_plain ON preview_bindings(plain_source_id);
