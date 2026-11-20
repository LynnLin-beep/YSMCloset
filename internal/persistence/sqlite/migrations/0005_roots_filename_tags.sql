-- 0005_roots_filename_tags.sql — 逐根开启「文件名 ↔ 自定义标签」同步（ADR 0002）
--
-- 背景：ADR 0002 把源目录从「只读快照」改成「受控可写」——开启的根下，管理器会把
-- 自定义标签（custom）写回文件名（os.Rename），也会从文件名读词元生成标签。
--
-- 约束：
--   * 默认 0（关闭）：写用户文件是破坏性操作，不能因为升级就默认打开。
--   * 只影响显式开启的根；未开启的根仍然只读（可读文件名建议标签，但绝不改名）。
--   * 既有行在 ALTER 后自动取默认值 0，历史数据行为不变。
ALTER TABLE roots ADD COLUMN filename_tags INTEGER NOT NULL DEFAULT 0;
