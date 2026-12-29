package mariadb

// 本文件只放"物化组头开关"的装配面（设计稿 §14.2 的 `YSMCLOSET_GROUP_HEAD=0`）。
//
// 为什么开关在适配器上而不是 app.Config 里：收敛发生在 SQL 里，读路径的形态由适配器决定；
// app 层看不到也管不着"这一条查询是索引扫还是全扫聚合"。app.Config 只保留同名的
// 生效状态用于 doctor 展示（见 internal/app/app.go 的 Config.GroupHeadDisabled），
// 真正的切换点在这里，且必须在 Open 之后、第一次检索之前完成。

// SetGroupHead 打开/关闭物化组头读路径（默认开启）。
//
// 传入 false 时读路径退回 collapsedGroupsSQL 现算：**结果逐字段相同**（适配器层有
// 同一数据集上的对照用例），只是把 §14 省下的那部分代价付回去。它的用途是运维排障
// （怀疑物化列坏了、doctor 报了不一致）与对照测试，不是常规配置。
//
// 为什么用 setter 而不是 Open 的参数：Open 的签名被 cmd/tests/parity 等十几处调用，
// 为一个排障开关改签名只会制造无谓的改动面；而跨进程配置仍走 YSMCLOSET_GROUP_HEAD（wire 负责读）。
func (db *DB) SetGroupHead(enabled bool) {
	if db == nil {
		return
	}
	db.noGroupHead = !enabled
}

// SetGroupHeadRatio 设置"需要补正的组占总组数"的比例阈值（百分比；0/负值 ⇒ 默认 50）。
//
// 为什么是比例而不是绝对行数（2026-11-30 实测裁决，ADR 0008）：绝对值与规模绑死——
// "不匹配行数 ≈ 受限比例 × 模型数"随库线性增长，同一个受限比例在 5 万模型上走快路径、
// 在 50 万模型上被永久挡住（15,000 行 > 8192），每条请求都退回现算。
//
// 50% 的依据：50k×2 实测，需要补正的组占比 52% 时快路径 436 ms vs 现算 487 ms（只快 10%，
// 越过就翻转），26% 时 315 vs 526 ms。比例制让同一个数据形状在不同规模上得到同一个结论。
func (db *DB) SetGroupHeadRatio(percent int) {
	if db == nil {
		return
	}
	if percent < 0 {
		percent = 0
	}
	db.groupHeadRatio = percent
}
