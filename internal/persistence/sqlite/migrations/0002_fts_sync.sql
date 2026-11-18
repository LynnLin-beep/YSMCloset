-- 0002_fts_sync.sql — models_fts 与 models 的同步触发器
--
-- 背景：0001 把 models_fts 建成独立（非 external content）的 FTS5 表，rowid 与
-- models.rowid 对齐。仓储在写入时手动维护也能工作，但只要 models 行经其它路径
-- 变化（CASCADE 删除、管理员运维 SQL），索引就会与目录脱节并泄漏已删除模型的
-- 检索命中。这里用触发器把同步下沉到 schema，使「models_fts 行数随模型增删同步」
-- 对任何写入路径都成立（计划 T3 测试清单）。
--
-- 只索引模型名称相关文本：name = display_name，body = search_key
-- （search_key 由 internal/search 归一后经 ModelRepo.UpdateSearchKey 写入）。

CREATE TRIGGER trg_models_fts_ai
AFTER INSERT ON models
BEGIN
    INSERT INTO models_fts (rowid, name, body)
    VALUES (new.rowid, new.display_name, new.search_key);
END;

CREATE TRIGGER trg_models_fts_au
AFTER UPDATE OF display_name, search_key ON models
BEGIN
    DELETE FROM models_fts WHERE rowid = old.rowid;
    INSERT INTO models_fts (rowid, name, body)
    VALUES (new.rowid, new.display_name, new.search_key);
END;

CREATE TRIGGER trg_models_fts_ad
AFTER DELETE ON models
BEGIN
    DELETE FROM models_fts WHERE rowid = old.rowid;
END;
