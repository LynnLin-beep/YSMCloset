package sqlite

import (
	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

// 本文件是可见性谓词的**唯一**实现点（设计稿 §4.1/§4.2；计划 T3 要求 3）。
//
// 语义：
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
func restrictedClause(vis domain.VisibilityFilter) (string, []any) {
	expr, args := restrictedMismatchExpr(vis)
	return `NOT (` + expr + `)`, args
}

// restrictedMismatchExpr 返回「该模型有至少一个当前主体不可读的受限标签」的布尔表达式。
//
// 为什么把它拆出来：可见性谓词现在有两个使用者——
//   - restrictedClause：`NOT (<expr>)`，正常读路径；
//   - searchMismatchWhere（§14.2 的回退集 H）：`<expr>` 本身，即它的**补**。
//
// 两处必须引用同一份表达式，否则"哪些行因为标签不可见"会出现两个答案，
// 而 H 漏掉一个组就等于该组从列表里消失。
func restrictedMismatchExpr(vis domain.VisibilityFilter) (string, []any) {
	if len(vis.GroupIDs) == 0 {
		// 主体没有任何组：任何受限标签都不满足。
		// 这里刻意避免生成 `IN ()`（SQLite 语法错误），改为直接判断是否存在受限标签。
		return `EXISTS (
			SELECT 1 FROM model_tags vmt
			JOIN tag_policies vtp ON vtp.tag_id = vmt.tag_id
			WHERE vmt.model_id = m.id
		)`, nil
	}
	return `EXISTS (
			SELECT 1 FROM model_tags vmt
			JOIN tag_policies vtp ON vtp.tag_id = vmt.tag_id
			WHERE vmt.model_id = m.id
			  AND NOT EXISTS (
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
