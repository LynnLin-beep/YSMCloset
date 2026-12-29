package mariadb

import (
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件是可见性谓词的**唯一**实现点（设计稿 §4.1/§4.2）。
//
// 语义（与 sqlite 适配器逐条一致）：
//
//	可读 = m.state='published' AND s.status='active'
//	       AND 对模型每个受限标签 t：groups(p) ∩ allowed(t) ≠ ∅
//
// 其中「受限标签」= 在 tag_policies 中存在行的标签；没有策略行的标签不增加限制。
// allowed(t) 为空（tag_policies 有行但 tag_policy_groups 无行）时任何主体都不满足，
// 因此该模型对所有人不可见。
//
// 所有查询必须使用 visibleFrom 作为 FROM 片段（别名 m=models、s=sources），
// 否则谓词引用的列不存在。上层不得自行拼装这一段 SQL。

// visibleFrom 是可见性查询固定的 FROM 片段。
const visibleFrom = ` FROM models m JOIN sources s ON s.id = m.source_id`

// restrictedClause 返回「模型上的每个受限标签都被当前主体满足」的布尔 SQL 表达式。
//
// 该表达式可同时用于 WHERE 与 SELECT（ListPending 用它判断是否需要脱敏），
// 参数为 vis.GroupIDs。
//
// 形态选择（2026-11-20 性能基线）：谓词写成「模型 ID 不在不可读标签的模型集合里」，
// 而不是「不存在某个不可读的受限标签」。两者语义完全相同（受限标签 = 在 tag_policies
// 里存在行的标签；不可读 = 该标签的允许组与主体组无交集），但执行代价差一个数量级：
//
//	旧形态：对每个候选模型，读它自己的全部 model_tags 行，逐行 JOIN tag_policies
//	        判断是否有策略、再判断是否允许 —— 每个模型约 5 次查找。
//	新形态：不可读受限标签集合（通常 0~2 个）是**不相关子查询**，整条语句只物化一次；
//	        之后每个模型只做一次反连接（anti-join）探测。
//
// 实测（50,000 模型 / 250,000 关联 / 2 vCPU）：countVisible 从 81 ms → 62 ms，
// 而在分面聚合里从「把整条分面查询拖到 400 ms」降到「几乎免费」（198 ms 不变）。
//
// 注意：`NOT IN` 在此是安全的——子查询只投影 model_tags.model_id，而它是主键列，
// 不可能为 NULL（`x NOT IN (…NULL…)` 才是三值逻辑陷阱）。
func restrictedClause(vis domain.VisibilityFilter) (string, []any) {
	sub, args := restrictedModelIDs(vis)
	return `m.id NOT IN (` + sub + `)`, args
}

// restrictedModelIDs 返回「因受限标签而不可读」的模型 ID 子查询（不含外层 IN / NOT IN）。
//
// 为什么把它单独拆出来：可见性谓词现在有两个使用者——
//   - restrictedClause：`m.id NOT IN (<sub>)`，正常读路径；
//   - searchMismatchWhere（§14.2 的回退集 H）：`m.id IN (<sub>)`，即它的**补**。
//
// 两处必须引用同一份子查询文本，否则"哪些行因为标签不可见"会出现两个答案——
// 那正是 ACL 回退集最危险的失效方式（H 漏掉一个组 = 该组从列表里消失）。
func restrictedModelIDs(vis domain.VisibilityFilter) (string, []any) {
	if len(vis.GroupIDs) == 0 {
		// 主体没有任何组：任何受限标签都不满足，因此带任一受限标签的模型都不可读。
		// 刻意避免生成 `IN ()`（MariaDB 语法错误）。
		return `
			SELECT vmt.model_id FROM model_tags vmt
			JOIN tag_policies vtp ON vtp.tag_id = vmt.tag_id`, nil
	}
	return `
			SELECT vmt.model_id FROM model_tags vmt
			WHERE vmt.tag_id IN (
				SELECT vtp.tag_id FROM tag_policies vtp
				WHERE NOT EXISTS (
					SELECT 1 FROM tag_policy_groups vpg
					WHERE vpg.tag_id = vtp.tag_id
					  AND vpg.group_id IN (` + placeholders(len(vis.GroupIDs)) + `)
				)
			)`, idArgs(vis.GroupIDs)
}

// visibleClause 返回完整的可读条件（发布状态 + 来源有效 + 受限标签全部满足）。
//
// 账户有效性（active）由认证/授权层在构造 VisibilityFilter 之前判定；
// 管理角色不带来额外读取权，因此这里不看 vis.Role。
func visibleClause(vis domain.VisibilityFilter) (string, []any) {
	restricted, args := restrictedClause(vis)
	return `m.state = 'published' AND s.status = 'active' AND ` + restricted, args
}
