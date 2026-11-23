package mariadb

// 本文件只放"物化组头开关"的装配面（设计稿 §14.2 的 `YMM_GROUP_HEAD=0`）。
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
// 为一个排障开关改签名只会制造无谓的改动面；而跨进程配置仍走 YMM_GROUP_HEAD（wire 负责读）。
func (db *DB) SetGroupHead(enabled bool) {
	if db == nil {
		return
	}
	db.noGroupHead = !enabled
}

// SetGroupHeadLimit 设置回退集 H 的规模上限（0/负值 ⇒ 默认 defaultGroupHeadCorrectionLimit）。
//
// 为什么可配：这是**性能开关**，而不同部署的组规模差一个数量级（单机 5k 组 vs 50k 组）。
// 写死的任何值都会在某一边翻车——Fix round 2 的 512 就是在 50k×2 + 3% 受限数据上
// 把 736 个被挡头判成"超限"，于是每条请求都退回现算（重建 363.6 ms）。默认提到 4096，
// 并用 YMM_GROUP_HEAD_LIMIT 留给运维按自己的库调。
func (db *DB) SetGroupHeadLimit(limit int) {
	if db == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	db.groupHeadLimit = limit
}
