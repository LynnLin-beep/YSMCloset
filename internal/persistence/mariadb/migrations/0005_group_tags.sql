-- 0005_group_tags.sql — 组级标签索引（model_group_tags）
--
-- 为什么需要这张表：分面/联想的计数口径是「加上这个筛选会得到多少个组」（round 13 的
-- 裁决），而"组"是按组键收敛后的结果。若每次请求都用
-- `model_tags ⋈ 未收敛可见集 + COUNT(DISTINCT 组键)` 现算，等于把整个可见集物化一遍
-- 再对 (tag_id, 组键) 去重——20k 模型 / 5k 组实测整页 159.7 → 251.3 ms、p95 412.9 ms，
-- 越预算（round 13-A §5）。组标签集是**低频写、高频读**的派生数据：只有版本加/删标签、
-- 改归属时才变，检索时每请求读几十次，所以把它物化成一张表（round 13-A2 的裁决）。
--
-- 为什么键是 group_key 而不是 group_id：未分组的模型没有 group_id（NULL），但它们在
-- 分面里同样"自成一组"（组键 `model:<id>`，见 search.go 的 groupKeyExpr）。
-- 用 group_key 一张表同时覆盖"有组"与"未分组"两种键，读路径只要
-- `JOIN model_group_tags gt ON gt.group_key = v.group_key`，不必为 NULL 写第二个分支；
-- 而 group_key 本身就是收敛用的那个键，于是"分面数出来的组"与"列表收敛出来的行"
-- 是同一批键——口径不可能分叉。
--
-- 主键 (group_key, tag_id) 直接承载两件事：唯一性（同组同标签只一行 = 索引本身就是
-- 组的标签**集合**）与读路径的定位（按组键取该组全部标签，前缀即主键）。
-- group_key 用 VARCHAR(255) 与 model_groups.group_key 同宽（组键来自文件名，最长 255）；
-- InnoDB DYNAMIC 行格式下主键上限 3072 字节，utf8mb4 的 255*4 + 40*4 = 1180 字节够用。
-- （model_groups 那里用 SHA2 生成列是为了绕开"长键唯索引"的老限制，这里主键必须就是
-- 组键本身——JOIN 条件要用它，多一个哈希列只会多一次计算。）
--
-- tag_id 用 VARCHAR(40)：生产 tag id 是 `tag_` + 26 字符 base32 = 30 字符，40 是留足
-- 余量的上界；它**不是** model_tags.tag_id(VARCHAR(64)) 的镜像，本表只承载当前会产生
-- 的 id 宽度（超长 id 会在写入时立刻报错，而不是安静截断）。
--
-- 幂等（MariaDB 的 DDL 隐式提交，迁移正文与版本记录不可能同事务）：
--   * 建表/索引用 IF NOT EXISTS；
--   * 回填用 ON DUPLICATE KEY UPDATE 而不是 INSERT IGNORE —— 后者会把"数据太长/类型
--     不匹配"一起吞掉，回填静默少行比迁移失败更难查（与 db.go 包注释第 7 条同一裁决）。

CREATE TABLE IF NOT EXISTS model_group_tags (
    group_key VARCHAR(255) NOT NULL,
    tag_id    VARCHAR(40)  NOT NULL,
    PRIMARY KEY (group_key, tag_id),
    KEY idx_group_tags_tag (tag_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 回填：从现有数据算出「每个组键的标签并集」。
-- 同组多版本在这里被 DISTINCT 折成一行——这正是读路径每请求省下的那次去重。
-- 回填只覆盖"迁移这一刻"的数据；此后由 PatchMetadata / AssignGroup / AssignMembers
-- 与标签合并/删除维护（两条写路径都要求在同一事务内完成，见 group_tags.go 顶部）。
-- 组键表达式与 search.go 的 groupKeyExpr 逐字相同（COALESCE(group_id, 'model:' || id)）。
INSERT INTO model_group_tags (group_key, tag_id)
SELECT DISTINCT COALESCE(m.group_id, CONCAT('model:', m.id)), mt.tag_id
  FROM model_tags mt
  JOIN models m ON m.id = mt.model_id
ON DUPLICATE KEY UPDATE group_key = model_group_tags.group_key;
