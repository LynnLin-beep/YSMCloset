package mariadb

import (
	"context"
	"fmt"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 本文件是「组级标签索引」（model_group_tags）在**运行期**的唯一维护点。
// 与 sqlite 版 group_tags.go 逐条对应（同一套语义，只有方言不同）。
//
// 为什么需要维护：索引是派生数据（组标签 = 组内所有版本标签的并集），分面/联想读它
// 来回答「加上这个筛选会得到多少个组」（见 search.go 的 facetGroupCounts / suggestVisible）。
// 它的来源只有两处：
//  1. 迁移 0005 的纯 SQL 回填（只覆盖"迁移那一刻"的存量数据）；
//  2. 本文件的四个写入入口：PatchMetadata（加/删标签）、AssignGroup（ingest 与回填）、
//     Groups().AssignMembers（管理端拆分/并入）、Tags().Merge/Delete（标签合并/删除）。
//
// 漏掉任何一处，索引就会长期漂移——而漂移的表现只是"分面数字不对"，没有任何报错，
// 下一次检索也不会自我修正（维护是"重算受影响的组"，不是全量重建）。所以：
//   - 每次维护都必须在**与 model_tags / models.group_id 写入的同一个事务**里完成；
//   - 写路径覆盖由 group_tags_test.go 的不变量测试（随机 20 次写后集合相等）钉住。
//
// 为什么按 group_key 重算整个组，而不是按 model_id 增量：组的标签集是**并集**，
// 一个版本的增删会改变整组的集合（同组其它版本可能仍持有该标签）。增量维护必须先回答
// "组内还有别的版本持有吗"——那正是这份要维护的数据本身。重算一个组是两条走主键/
// 索引的语句，组内版本数很小（20k 模型 / 5k 组实测），代价可忽略。

// groupTagModelKey 读模型当前的组键（与收敛用的 groupKeyExpr 是**同一份表达式**）。
//
// 写路径必须用它而不是自己拼 `group_id`：未分组的组键是 `model:<id>`，
// 与读路径 JOIN 的键必须逐字节相同，否则索引写进去也匹配不上。
func groupTagModelKey(ctx context.Context, q querier, id domain.ModelID) (string, error) {
	var key string
	if err := q.QueryRowContext(ctx,
		`SELECT `+groupKeySQL("gm")+` FROM models gm WHERE gm.id = ?`, id).Scan(&key); err != nil {
		if errNotFound(err) {
			return "", domain.ErrNotFound
		}
		return "", fmt.Errorf("mariadb: read group key of %s: %w", id, err)
	}
	return key, nil
}

// recomputeModelGroupTags 重算"这个模型当前所属组"的标签集（PatchMetadata 用）。
//
// 只重算所属组：标签是版本上的属性，收敛按组做，改一个版本的标签只可能影响它自己那组。
func recomputeModelGroupTags(ctx context.Context, q querier, id domain.ModelID) error {
	key, err := groupTagModelKey(ctx, q, id)
	if err != nil {
		return err
	}
	return recomputeGroupTags(ctx, q, key)
}

// recomputeGroupTags 重算一个组键的标签集：先删后插（调用方保证在同一事务内）。
//
// 两条语句都是"按组键定位"：
//   - DELETE 走主键前缀（group_key 是主键第一列）；
//   - INSERT … SELECT 的 WHERE 用的是**同一个** groupKeySQL("gm")，所以"删掉的键"
//     与"插进去的键"不可能不是同一个（复制一份表达式就是漂移的开始）。
//
// 用 DELETE + INSERT…SELECT 而不是"先查后比较再增删"：后者要读整组再逐行 diff，
// 语句更多且中间态（部分增删）在事务里读过一次就会不一致；这里的两条语句在事务内
// 是原子的，且 INSERT … SELECT DISTINCT 天然处理"同组多版本持有同一标签"的并集。
func recomputeGroupTags(ctx context.Context, q querier, groupKey string) error {
	if _, err := q.ExecContext(ctx,
		`DELETE FROM model_group_tags WHERE group_key = ?`, groupKey); err != nil {
		return fmt.Errorf("mariadb: clear group tags of %q: %w", groupKey, err)
	}
	if _, err := q.ExecContext(ctx,
		`INSERT INTO model_group_tags (group_key, tag_id)
		 SELECT DISTINCT ?, mt.tag_id
		   FROM models gm JOIN model_tags mt ON mt.model_id = gm.id
		  WHERE `+groupKeySQL("gm")+` = ?`, groupKey, groupKey); err != nil {
		return fmt.Errorf("mariadb: recompute group tags of %q: %w", groupKey, err)
	}
	return nil
}

// recomputeGroupTagsAfterGroupChange 在归属变化后重算旧、新两个组键（相同时跳过）。
//
// 为什么必须两个都重算：旧组失去一个成员（可能因此不再持有某标签），
// 新组多了一个成员（可能因此获得某标签）。只重算一侧会让另一侧长期留下幻影标签，
// 而分面会把幻影当真——徽标说有 1 个组，点下去筛出 0 个。
//
// 顺序（先旧后新）不影响结果：两次重算各自读的是同一个已提交的新状态。
func recomputeGroupTagsAfterGroupChange(ctx context.Context, q querier, oldKey, newKey string) error {
	if oldKey == newKey {
		return nil
	}
	if err := recomputeGroupTags(ctx, q, oldKey); err != nil {
		return err
	}
	return recomputeGroupTags(ctx, q, newKey)
}

// ungroupedKey 返回"未分组"的组键（`model:<id>`），与 groupKeyExpr 的 COALESCE 分支同形。
//
// 只在"解除归属"时用来省一次读回：detach 之后该行的 group_id 一定是 NULL，
// 新键就是它；仍要走 recomputeGroupTags（而不是手写 INSERT），保持维护只有一个出口。
func ungroupedKey(id domain.ModelID) string {
	return "model:" + string(id)
}
