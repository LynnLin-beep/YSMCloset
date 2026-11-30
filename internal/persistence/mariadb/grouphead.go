package mariadb

// 本文件是设计稿 §14「物化组头」的全部实现（与 sqlite 侧 grouphead.go 逐条同形）：
//
//	写维护 refreshGroupHeads —— 在既有写事务内重算受影响组的 is_group_head/group_version_count；
//	读路径 resolveGroupHeads —— 用物化列取"可见收敛后的代表版本"，并用回退集 H 兜住 ACL；
//	自检     GroupHeadMismatches —— doctor 的"头与现算不一致"行数。
//
// 为什么值得为它单独一个文件：§14 的本意是"把收敛从读时的聚合挪到写时的一列"。
// 挪动之后，正确性不再由一条 SQL 自己保证，而由**两件事**共同保证：
//   1. 每个改变"组内版本集合或版本间次序"的写路径都在同一事务里重算（漏一个就静默错）；
//   2. 读路径把"全局头"翻译成"这个主体的可见代表"（ACL 回退集 H）。
// 这两件事必须放在一起看才有意义，所以集中在一个文件里，并用 doctor 的全量自检兜底。

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/domain"
)

// defaultGroupHeadCorrectionLimit 是回退集的**每分支读行预算**的默认值（见
// collectMismatchGroups：一行 = 一个不匹配成员，所以它实际限住"不匹配模型数"，
// 而 H 的组数必然 ≤ 它）。
//
// **2026-11-30 四档数据集重测，从 4096 提到 8192**（50k×2，受限比例从 3% 到 30%）：
//
//	受限比例  不匹配行  默认 4096 下              8192 下
//	  3%       1,500    181 ms（快路径）           同（不触发）
//	  6%       3,000    213 ms（快路径）           同（不触发）
//	 15%       7,484    526 ms（**退回现算**）     **322 ms（快路径）**
//	 30%      15,000    487 ms（**退回现算**）     同（仍退回，快路径只快 10%，不值得再放大）
//
// 旧注释估算"逐组点查 1–3 µs/组、4096 组 5–10 ms"被实测推翻：真实约 **20 µs/组**
// （7,478 组 143 ms），所以旧上限在"超过 4% 模型带不可读标签"的库上会把快路径整条关掉。
// 代价是关键词请求多读约 4,000 行（52.3 → 58.3 ms）——详见 collectMismatchGroups 的表。
// 可用 YMM_GROUP_HEAD_LIMIT 覆盖（见 wire.GroupHeadLimit / DB.SetGroupHeadLimit）。
const defaultGroupHeadCorrectionLimit = 8192

// correctionLimit 返回本仓储生效的回退集上限（0 ⇒ 默认值）。
//
// 为什么要做成实例配置而不是包级常量：这是**性能开关**，不同部署的库规模差一个数量级
// （单机 5k 组 vs 50k 组），写死在代码里的任何值都会在某一边翻车——Fix round 2 的
// 512 就是这么来的。零值回落默认值，保证"忘记配置"不会退化成 0（= 永不物化）。
func (r *modelRepo) correctionLimit() int {
	if r.groupHeadLimit > 0 {
		return r.groupHeadLimit
	}
	return defaultGroupHeadCorrectionLimit
}

// refreshGroupHeads 在既有写事务内重算给定组的 is_group_head 与 group_version_count。
//
// 调用约定（**每一条改变组内版本集合或版本间次序的写路径都必须调它**）：
//   - AssignGroup：旧组 + 新组（归属、版本号、排序键都可能变）；
//   - AssignMembers：被移动模型的旧组 + 新组；
//   - detachGroup：旧组（本行自己的列在 detach 语句里直接写成 1/1）；
//   - PatchMetadata / SetState / Publish：updated_at 变化会改变"同 version_sort 时谁赢"，
//     所以该行所在的组要重算；
//   - Create：新行是未分组的自成一组，写 (1, 1) 即可，不需要本函数。
//
// 组键为空的 id 被忽略（未分组行没有"组"可重算：它自己就是一组，恒为头、计数 1）。
// 已经不存在的组（成员被搬空）也没有行可写——UPDATE 自然 0 行，不是错误。
//
// 为什么用一条带窗口函数的 UPDATE 而不是"先查头再写"：组只有 2~3 行，但调用点可能一次
// 涉及两个组；一条语句既读又写会撞 ERROR 1093，所以用一个物化的派生表（子查询）作为
// 写入源——这是 MariaDB 允许"更新一张表同时从它读"的标准写法。
func refreshGroupHeads(ctx context.Context, q querier, groupIDs []string) error {
	ids := uniqueNonEmpty(groupIDs)
	if len(ids) == 0 {
		return nil
	}
	query := `UPDATE models m
	  JOIN (SELECT w.id AS id, w.rn AS rn, w.cnt AS cnt
	          FROM (SELECT id,
	                       ROW_NUMBER() OVER (
	                           PARTITION BY group_id
	                           ORDER BY version_sort DESC, updated_at DESC, id ASC) AS rn,
	                       COUNT(*) OVER (PARTITION BY group_id) AS cnt
	                  FROM models
	                 WHERE group_id IN (` + placeholders(len(ids)) + `)) w) d ON d.id = m.id
	   SET m.is_group_head = (d.rn = 1), m.group_version_count = d.cnt`
	if _, err := q.ExecContext(ctx, query, stringArgs(ids)...); err != nil {
		return fmt.Errorf("mariadb: refresh group heads: %w", err)
	}
	return nil
}

// modelGroupID 读该行当前的 group_id（NULL ⇒ ""）。
//
// 写路径在改归属或 updated_at **之前**读它：改完就再也查不到"旧组是哪个"，
// 而旧组恰恰是最容易漏维护的那一半（模型从 A 组搬到 B 组，A 组少了一个成员）。
func modelGroupID(ctx context.Context, q querier, id domain.ModelID) (string, error) {
	var gid string
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(group_id, '') FROM models WHERE id = ?`, id).Scan(&gid); err != nil {
		if errNotFound(err) {
			return "", domain.ErrNotFound
		}
		return "", fmt.Errorf("mariadb: read group of %s: %w", id, err)
	}
	return gid, nil
}

// 一条注记（2026-11-30 两次实测否决）：
//
// 逐组补正（correctedGroupHeads）与取头 id（headIDsOfGroups）**都不切块**。
// 起因是怀疑 `eq_range_index_dive_limit`（MariaDB 默认 200）：|H|=7,478 时两条语句的
// IN 列表都远超它，补正那条还扫了 106,592 行（应 ~15,000）。但两组 A/B 都反向：
//
//	逐组补正 切成 200 一组：143 ms → **737 ms**（64 条语句，扫 1,008,264 行）
//	取头 id  切成 200 一组：整次重建 436 ms → **523 ms**
//
// 也就是说"IN 列表越长计划越差"在这两条 SQL 上不成立：长列表反而让优化器选了
// 只读匹配行的连接顺序，而小块每块都退化成"扫全部头再过滤"。结论：保持单语句，
// 把 7,478 组的补正代价（143 ms）当作这一层的**已知成本**记录在案（§11.14），
// 要再降只能换查询形状（例如把窗口函数改成"按组取 max(version_sort)"的索引序扫描），
// 那是另一块工作，且要重新面对 §14 的 ACL 不变量。

// groupHeadRow 是物化头路径解析出的一行代表版本（id + 可见版本数 + 排序键）。
type groupHeadRow struct {
	id      domain.ModelID
	groupID string
	count   int32
	updated int64
}

// resolveGroupHeads 用物化列解析「这个主体可见的、收敛后的有序代表集合」，即
// collapsedGroupsSQL 现算结果的**逐字段等价物**（设计稿 §14.2）。
//
// 算法（顺序即实现顺序）：
//  1. **回退集 H**：列出"含有至少一个不匹配（可见性 / 筛选）成员的组"。H 为空表示
//     每个组的成员对本请求全都匹配——此时物化列（全局头 + 全局计数）就是答案；
//  2. H 超过 correctionLimit() ⇒ 返回 ok=false，调用方退回现算（结果相同）；
//  3. 主查询：`is_group_head = 1 AND <可见性 + 筛选>`，按 (updated_at DESC, id ASC) 定序；
//  4. H 里的每个组**逐组重算**：最高可见版本当代表，`versionCount` 取可见计数
//     （一条带窗口的批量查询，组只有 2~3 行）；
//  5. 合并：主查询里属于 H 的行被第 4 步的结果**替换**（不是追加），再排序、截断。
//
// 为什么"替换"而不是"追加 + 去重"：一个组的主查询行与 H 行是同一条主键，去重会把
// 谁留下交给排序的稳定性；显式替换才能保证"计数一定是可见计数"。
//
// 正确性要点（也就是 §14.2 的不变量）：
//   - H 之外的组 ⇒ 全体成员都匹配 ⇒ 全局计数 == 可见计数，versionCount 直接用；
//   - H 之内的组 ⇒ 一律用重算结果，绝不用全局计数；
//   - 主查询里属于 H 的头一定是"匹配但组内有成员不匹配"，替换后计数被修正；
//   - 头不匹配的组不会出现在主查询里，只能由 H 重新找回（这就是 ACL 回退的全部意义）。
//
// after/limit 是**分页**（SearchVisible 用）：after 为 nil、limit 为 0 时返回整份列表
// （代表 id 快照用）。返回的 total 是"匹配的组数"（与现算收敛的 TotalEstimate 同义），
// 与 limit 无关。
func (r *modelRepo) resolveGroupHeads(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec,
	after *domain.CursorPosition, limit int, needTotal bool) ([]groupHeadRow, int, bool, error) {
	where, args := searchWhere(vis, spec, nil)

	corrections, exceeded, err := r.groupHeadCorrections(ctx, vis, spec)
	if err != nil {
		return nil, 0, false, err
	}
	if exceeded {
		// 回退集太大：逐组点查不划算，交给现算路径（结果一样）。
		// 注意这里是"超过阈值就整条请求回退"，而不是"只处理前 512 个"——
		// 后者会漏掉组，等于丢行。
		return nil, 0, false, nil
	}

	// 主查询：**所有**的头，不带任何可见性/筛选条件。
	//
	// 为什么可以不带：凡是"头不匹配本请求"的组，一定有成员不匹配 ⇒ 该组必在回退集 H 里
	// （H 的定义就是这个），于是它的头会在下面被丢掉、由重算结果替换。换句话说
	// 可见性判断**全部**由 H 承担，主查询只需要"谁版本最高"这一个全局事实。
	// 这不是偷懒，而是性能上的关键：把 state/source/受限标签/关键词条件都从这条路上去掉后，
	// 这条查询变成 idx_models_group_head 上的纯索引扫描（50k×2 实测 2.6 ms），
	// 而带可见性条件的同一句是 36 ms（sources 与受限标签的反连接各要付一次）。
	//
	// LIMIT 里加上 |H| 是因为要把 H 组的头丢掉，丢掉的行必须能被后面的行补上。
	//
	// 丢弃按**头 id** 而不是按 group_id：H 非空时先把这些组的头 id 取成一个小集合
	// （一条走 idx_models_group_version 的点查，|H| 行），主查询就恒定只投影三列。
	// 为什么不做成"把 group_id 带进主查询再按组丢"：那是给 25k 行每行多带 35 字节
	// （50k×2 实测约 10 ms），而这次点查只有 |H| 行。
	dropIDs := make(map[domain.ModelID]struct{}, len(corrections))
	if len(corrections) > 0 {
		ids, err := r.headIDsOfGroups(ctx, corrections)
		if err != nil {
			return nil, 0, false, err
		}
		dropIDs = ids
	}
	headQuery := `SELECT m.id, m.group_version_count, m.updated_at FROM models m WHERE m.is_group_head = 1`
	headArgs := []any{}
	if after != nil {
		headQuery += ` AND (m.updated_at < ? OR (m.updated_at = ? AND m.id > ?))`
		headArgs = append(headArgs, after.UpdatedAtMicro, after.UpdatedAtMicro, string(after.ModelID))
	}
	// 定序：分页（limit>0）交给 SQL——只回 limit+|H| 行，filesort 的代价是常数级；
	// 整份快照（limit=0）**不在 SQL 里排序**，回 Go 侧排：ORDER BY 是 (updated_at DESC,
	// id ASC) 这种混合方向，索引只能给出 (DESC, DESC)，于是 MariaDB 必须 filesort 整份集合。
	// 50k×2 实测：带 ORDER BY 的整份扫描 55-62 ms，不带 16-20 ms（Go 侧 sort.Slice ≈3 ms）。
	ordered := limit > 0
	if ordered {
		headQuery += ` ORDER BY m.updated_at DESC, m.id ASC`
	}
	if limit > 0 {
		headQuery += ` LIMIT ?`
		headArgs = append(headArgs, limit+len(corrections))
	}

	heads, err := scanGroupHeadRows(ctx, r.q, headQuery, headArgs, false)
	if err != nil {
		return nil, 0, false, err
	}

	rows := make([]groupHeadRow, 0, len(heads)+len(corrections))
	for _, h := range heads {
		if _, drop := dropIDs[h.id]; drop {
			// 这个组有成员不匹配本请求：全局计数不可信，交给下面的重算。
			continue
		}
		rows = append(rows, h)
	}

	corrected, err := r.correctedGroupHeads(ctx, where, args, corrections)
	if err != nil {
		return nil, 0, false, err
	}
	rows = append(rows, corrected...)

	// total 用**计数**而不是 len(rows)：rows 可能被 limit 截断（快照上限 / 一页）。
	// total = 头总数 − 落在 H 里且头匹配的组数 + H 里找到代表的组数。
	total := len(rows)
	if needTotal {
		var err error
		total, err = r.countGroupHeads(ctx, corrections, len(corrected))
		if err != nil {
			return nil, 0, false, err
		}
	}

	// 合并后按 (updated_at DESC, id ASC) 定序。
	// 分页路径上 SQL 已经排好序，只有 H 非空时才需要在 Go 里重排（别名已乱）；
	// 整份快照路径上 SQL 没排序（见上），所以一定要在 Go 里排。
	if (!ordered || len(corrected) > 0) && len(rows) > 1 {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].updated != rows[j].updated {
				return rows[i].updated > rows[j].updated
			}
			return rows[i].id < rows[j].id
		})
	}
	if after != nil {
		// 主查询已在 SQL 里跳过游标之前的行；H 重算的行必须在这里做同一件事
		// （代表版本的 updated_at 与它的头无关，可能落在游标两侧）。
		filtered := rows[:0]
		for _, row := range rows {
			if row.updated < after.UpdatedAtMicro ||
				(row.updated == after.UpdatedAtMicro && row.id > after.ModelID) {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, total, true, nil
}

// groupHeadCorrections 返回回退集 H：含有至少一个**不匹配**成员的组（group_id 非空）。
//
// 语义：`NOT (<可见性 + 筛选>)` 的行所在的组——这些组的"全局头/全局计数"不可信。
// 只投影 group_id（§14.2 的安全要求：H 本身不泄露任何不可见内容），并带 LIMIT
// 做提前停止：一旦超过上限，调用方就走现算路径，不必把整份集合取回来。
//
// 谓词用 searchMismatchWhere（结构化取反，**不是** `NOT (<where>)`）：后者在 50k 上
// 实测 104 ms/请求，前者 11 ms。两者的补集关系有专门的对照用例
// （TestMismatchPredicateIsComplement）逐行钉住，避免"取反写错 ⇒ 某些组不回退 ⇒ 丢行"。
func (r *modelRepo) groupHeadCorrections(ctx context.Context, vis domain.VisibilityFilter, spec domain.SearchSpec) ([]string, bool, error) {
	groups, _, exceeded, err := r.collectMismatchGroups(ctx, groupHeadMismatchBranches(vis, spec), r.correctionLimit())
	if err != nil {
		return nil, false, err
	}
	return groups, exceeded, nil
}

// correctedGroupHeads 对 H 里的每个成员求"最高可见版本"作为代表，并给出可见版本数。
//
// 两类成员：
//   - 真实组（group_id 非空）：逐组点查（一条批量语句，组只有 2~3 行），排序规则与
//     collapsedGroupsSQL 的打包键完全同一条——version_sort DESC, updated_at DESC, id ASC；
//   - 未分组行（伪组键 "model:<id>"）：它自成一组，"组内最高可见版本"就是它自己，
//     计数为 1；只需要用可见性 + 筛选条件逐行点判（|H| 很小）。
//
// 组内没有可见成员时该组不产出行（"组内无可见版本 ⇒ 组不出现"，§4.1）。
func (r *modelRepo) correctedGroupHeads(ctx context.Context, where string, args []any, groups []string) ([]groupHeadRow, error) {
	real, standalone := splitStandaloneGroups(groups)
	rows := make([]groupHeadRow, 0, len(groups))
	if len(real) > 0 {
		query := `SELECT t.id AS id, t.gid AS gid, t.cnt AS cnt, t.updated_at AS updated_at FROM (
	            SELECT m.id AS id, m.group_id AS gid, m.updated_at AS updated_at,
	                   COUNT(*) OVER (PARTITION BY m.group_id) AS cnt,
	                   ROW_NUMBER() OVER (
	                       PARTITION BY m.group_id
	                       ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC) AS rn` +
			visibleFrom + ` WHERE m.group_id IN (` + placeholders(len(real)) + `) AND ` + where + `) t
	          WHERE t.rn = 1`
		part, err := scanGroupHeadRows(ctx, r.q, query, append(stringArgs(real), args...), true)
		if err != nil {
			return nil, err
		}
		rows = append(rows, part...)
	}
	if len(standalone) > 0 {
		query := `SELECT m.id AS id, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid,
		                 1 AS cnt, m.updated_at AS updated_at` +
			visibleFrom + ` WHERE m.id IN (` + placeholders(len(standalone)) + `) AND ` + where
		part, err := scanGroupHeadRows(ctx, r.q, query, append(stringArgs(standalone), args...), true)
		if err != nil {
			return nil, err
		}
		rows = append(rows, part...)
	}
	return rows, nil
}

// standaloneGroupPrefix 是"未分组行自成一组"的伪组键前缀。
//
// 与 domain.ModelSummary.GroupKey 的未分组约定一致（ADR 0003 §3）：SQL 与 JSON 对
// "谁和谁是一组"给出同一个答案。真实组 id 由 groupIDFor 生成（"mg_"+hash），
// 不可能以 "model:" 开头，所以这个前缀是安全的分派依据（见 groups.go 的 groupIDFor）。
const standaloneGroupPrefix = "model:"

// splitStandaloneGroups 把回退集 H 拆成"真实组 id"与"未分组模型 id"。
func splitStandaloneGroups(groups []string) (real, standalone []string) {
	for _, g := range groups {
		if strings.HasPrefix(g, standaloneGroupPrefix) {
			standalone = append(standalone, strings.TrimPrefix(g, standaloneGroupPrefix))
			continue
		}
		real = append(real, g)
	}
	return real, standalone
}

// countGroupHeads 数"匹配的组数"（与现算收敛的 TotalEstimate 同义）。
//
// total = 头总数 − |H| + H 里找到代表的组数。
//   - 头总数是一条纯索引 COUNT（不带任何可见性/筛选条件，50k×2 实测约 2.6 ms）；
//   - |H| ≤ 512，已经在手上，不必再查；
//   - 每个 H 成员恰好对应"一个被丢掉的头"（一个组一个头；未分组行自己是自己的头），
//     所以"丢掉的头数"就是 |H|。
func (r *modelRepo) countGroupHeads(ctx context.Context, groups []string, corrected int) (int, error) {
	var heads int
	if err := r.q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM models WHERE is_group_head = 1`).Scan(&heads); err != nil {
		return 0, fmt.Errorf("mariadb: count group heads: %w", err)
	}
	return heads - len(groups) + corrected, nil
}

// scanGroupHeadRows 执行一条投影 (id[, gid], cnt, updated_at) 的查询。
//
// withGroup=false 用于"回退集为空"的主查询：那时不需要 group_id（也不该为它付 0.9 MB 的传输）。
func scanGroupHeadRows(ctx context.Context, q querier, query string, args []any, withGroup bool) ([]groupHeadRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: scan group heads: %w", err)
	}
	defer rows.Close()
	var out []groupHeadRow
	for rows.Next() {
		var (
			row   groupHeadRow
			count int
		)
		var err error
		if withGroup {
			err = rows.Scan(&row.id, &row.groupID, &count, &row.updated)
		} else {
			err = rows.Scan(&row.id, &count, &row.updated)
		}
		if err != nil {
			return nil, fmt.Errorf("mariadb: scan group head row: %w", err)
		}
		row.count = int32(count)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate group heads: %w", err)
	}
	return out, nil
}

// GroupHeadMismatches 数"物化列与现算不一致"的行数（doctor 自检，设计稿 §14.4）。
//
// 口径：**全量精确**，一行算一处——把窗口函数现算出的 (头, 组计数) 与物化列逐行比较，
// 任一项不等就计 1。50k 行一次全扫（doctor 是离线自检，不在请求路径上）。
// 为什么不分批/抽样：这批列的失效方式是"某个写路径漏维护"，症状通常集中在少数被改过的组；
// 抽样会漏掉它们，而全量的代价只是几十毫秒。
//
// 返回的行数 > 0 表示**有写路径漏了重算**（或有人绕过仓储直接改库）。修法不是重复跑回填，
// 而是先查清是哪条路径漏了，再手工执行 0005 的回填。
func GroupHeadMismatches(ctx context.Context, q *sql.DB) (int64, error) {
	const query = `SELECT COUNT(*) FROM models m
	  JOIN (SELECT w.id AS id, w.rn AS rn, w.cnt AS cnt
	          FROM (SELECT id,
	                       ROW_NUMBER() OVER (
	                           PARTITION BY COALESCE(group_id, CONCAT('model:', id))
	                           ORDER BY version_sort DESC, updated_at DESC, id ASC) AS rn,
	                       COUNT(*) OVER (
	                           PARTITION BY COALESCE(group_id, CONCAT('model:', id))) AS cnt
	                  FROM models) w) d ON d.id = m.id
	 WHERE m.is_group_head <> (d.rn = 1) OR m.group_version_count <> d.cnt`
	var n int64
	if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
		return 0, fmt.Errorf("mariadb: count group head mismatches: %w", err)
	}
	return n, nil
}

// uniqueNonEmpty 去重并丢掉空串（组键为空 = 未分组，没有可重算的组）。
func uniqueNonEmpty(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// stringArgs 把字符串切片变成 []any（占位符参数）。
func stringArgs(ids []string) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// mismatchBranch 是回退集 H 的一个"候选分支"：一个**正向**集合 + 它自己的 LIMIT。
type mismatchBranch struct {
	sql  string
	args []any
}

// groupHeadMismatchBranches 构造回退集 H 的候选集合（§14.2）。
//
// 语义：这些集合的并集必须精确等于 `NOT (<searchWhere 的输出>)` —— 也就是"不匹配本请求
// 的行"。每个分支都投影 (mid, gid)，即模型 id 与它所属组。
//
// 为什么拆成若干**正向**分支，而不是一条 `NOT (<where>)` 或一条 OR 组合：
//   - `NOT (<where>)` 把整段条件变成不可索引的黑盒，50k×2 实测 104 ms/请求；
//   - 一条 OR 组合（德摩根展开）能落到索引上，但仍要**扫完整张 models 表**（17 ms），
//     而且 plan 一旦翻到"按行重算子查询"就退化（实测同样是 50 ms 级）；
//   - 拆成"每个不匹配原因一个分支 + 各自 LIMIT k+1"之后，每个分支都从**自己的索引**
//     出发：state 走 idx_models_state_updated、来源失效走 sources(status)、受限标签走
//     tag_policies 的小集合、关键词/分面走"反向集合"的前 k+1 行。代价与"不匹配的行数"
//     成正比，而与表大小无关 —— 这正是"正常库上 H 为 0 行"应有的成本。
//
// 阈值语义：分支各自最多回 k+1 行，调用方发现去重后的组数超过阈值就整条请求退回现算
// （结果相同）。所以"分支很多"不是问题，"某个分支真的很大"才会触发回退。
//
// **漂移风险**：这些分支与 searchWhere 必须互为补集；任何一边改了条件而另一边没改，
// 症状都是"某些组不回退"（丢行）或"多回退"（结果不一致）。护栏是
// TestMismatchBranchesAreComplementOfWhere：在真实库上逐 id 比较两边。
func groupHeadMismatchBranches(vis domain.VisibilityFilter, spec domain.SearchSpec) []mismatchBranch {
	restricted, restrictedArgs := restrictedModelIDs(vis)
	branches := []mismatchBranch{
		// 发布状态：idx_models_state_updated 上的非 published 区间（正常库上是空的）。
		{sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m
		        WHERE m.state <> 'published'`},
		// 来源失效：从 sources 侧驱动（status 上有索引），不与 models 全表纠缠。
		{sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM sources s
		        JOIN models m ON m.source_id = s.id
		       WHERE s.status <> 'active'`},
		// 受限标签：与 restrictedClause 共用同一份"不可读模型"子查询。
		{sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m
		        WHERE m.id IN (` + restricted + `)`, args: restrictedArgs},
	}

	for _, term := range spec.PrefixTerms {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		branches = append(branches, mismatchBranch{
			sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m
			       WHERE m.id NOT IN (SELECT kt.model_id FROM model_terms kt WHERE kt.term LIKE ? ESCAPE '\\')`,
			args: []any{escapeLike(term) + "%"},
		})
	}
	for _, lit := range spec.CJKLiterals {
		reqs, ok := literalTerms(lit)
		if !ok {
			// 关键词本身不可能命中：于是"不匹配"对所有行成立（整条请求随后会被阈值挡住）。
			branches = append(branches, mismatchBranch{
				sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m`,
			})
			continue
		}
		for _, req := range reqs {
			branches = append(branches, mismatchBranch{
				sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m
				       WHERE m.id NOT IN (SELECT kt.model_id FROM model_terms kt WHERE kt.term = ?)`,
				args: []any{req},
			})
		}
	}
	for _, typ := range domain.FacetTypes {
		ids := spec.Filters.ForType(typ)
		if len(ids) == 0 {
			continue
		}
		branches = append(branches, mismatchBranch{
			sql: `SELECT m.id AS mid, COALESCE(m.group_id, CONCAT('model:', m.id)) AS gid FROM models m
			       WHERE m.id NOT IN (SELECT fct.model_id FROM model_tags fct WHERE fct.tag_id IN (` +
				placeholders(len(ids)) + `))`,
			args: idArgs(ids),
		})
	}
	return branches
}

// collectMismatchGroups 依次执行回退集的各个分支，返回：
//
//	groups   —— 去重后的组键（真实组 id 或未分组伪组键）；
//	byModel  —— 模型 id → 组键（对照用例按模型 id 比较补集用）；
//	exceeded —— **这一份回退集不可信**：某一分支被 LIMIT 截断，或去重后的组数超过 limit。
//
// 为什么逐分支发查询、而不是拼成一条 UNION ALL：两个后端都**不允许**"带 LIMIT 的
// SELECT 直接参与 UNION ALL"（除非整条包在括号里，而 SQLite 又只接受特定位置的括号），
// 拼一条就得为方言差异写两套。逐分支发反而更简单，且每个分支天然只读它自己的
// k+1 行；一旦发现不可信，立刻返回、连剩下的分支都不发。
//
// **截断判定必须看"返回行数"，不能只看"去重后的组数"**（Fix round 1 的安全修复）：
// 每条分支都带 `LIMIT limit+1`，一条分支完全可能"不匹配行很多、但摊到的组很少"——
// 例如 260 个组、每组 2 条不匹配版本 ⇒ 520 行只覆盖 260 个组，`len(seen)=260 ≤ 512`，
// 旧实现据此判"没超限"，于是**静默少算 260 行里被截掉的那部分组**。后果不是变慢，
// 而是主查询（不带可见性）里那些组不被替换 ⇒ 不可见头直接进结果与分面（ACL 泄漏）。
// 因此：任一分支读满行上限即视为"被截断 ⇒ 这一份 H 不完整"，整条请求退回现算。
//
// **limit 的单位是"每个分支的读行预算"**（2026-11-30 用四档数据集校准）：
//
// 分支的每一行是"一个成员"（2 个版本的组，7,478 个组就有 14,932 行），所以
// limit 实际上限住的是"不匹配**模型**数"，而 H（组数）必然 ≤ 它。文档与
// YMM_GROUP_HEAD_LIMIT 一直把它写成"H 的上限（按组计）"，那个口径只在一个组只有 1 个
// 成员时成立——这是个容易踩的误解，所以现在按实测的语义写清楚。
//
// 为什么不能只放大这个数（关键取舍，实测）：
//
//	上限      h15（|H|≈6,500 组 / 7,484 行）      关键词请求（h3 库，`mik`）
//	 4,096    526 ms（**退回现算**）                52.3 ms
//	 8,192    315 ms（快路径）                      58.3 ms（+6 ms）
//	16,384    322 ms（快路径）                      95.3 ms（+43%）
//
// 也就是说：放大预算能救"很多模型带不可读标签"的库，但会**拖慢关键词请求**——
// 带选择性关键词时几乎所有模型都"不匹配"，分支必须读满预算才敢判"太大"，
// 每行约 2.4 µs。8,192 是两者的平衡点（关键词只贵 6 ms，而 6,500 组的库从
// 退回现算（526 ms）变回快路径（315 ms））。再往上就变成拿最常见的检索形态去补贴极端形态。
func (r *modelRepo) collectMismatchGroups(ctx context.Context, branches []mismatchBranch, limit int) ([]string, map[domain.ModelID]string, bool, error) {
	seen := make(map[string]struct{}, 16)
	byModel := make(map[domain.ModelID]string, 16)
	for _, b := range branches {
		query := b.sql
		args := append([]any{}, b.args...)
		if limit > 0 {
			query += ` LIMIT ?`
			args = append(args, limit+1)
		}
		rows, err := r.q.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, nil, false, fmt.Errorf("mariadb: group head corrections: %w", err)
		}
		rowsRead := 0
		for rows.Next() {
			var (
				mid domain.ModelID
				gid string
			)
			if err := rows.Scan(&mid, &gid); err != nil {
				rows.Close()
				return nil, nil, false, fmt.Errorf("mariadb: scan group head correction: %w", err)
			}
			byModel[mid] = gid
			seen[gid] = struct{}{}
			rowsRead++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, false, fmt.Errorf("mariadb: iterate group head corrections: %w", err)
		}
		rows.Close()
		// 截断（本分支读满了 limit+1 行）意味着"这份 H 不完整"——退回现算。
		if limit > 0 && rowsRead > limit {
			return nil, nil, true, nil
		}
	}
	groups := make([]string, 0, len(seen))
	for g := range seen {
		groups = append(groups, g)
	}
	return groups, byModel, false, nil
}

// headIDsOfGroups 取回这些组**当前的头** id（一条走 idx_models_group_version 的点查）。
//
// 用途：H 非空时主查询要"丢掉这些组的头"，用 id 集合判定比把 group_id 带进 25k 行便宜
// （见 resolveGroupHeads 的说明）。组可能已被搬空（没有头）——那就什么也取不到，正常。
func (r *modelRepo) headIDsOfGroups(ctx context.Context, groups []string) (map[domain.ModelID]struct{}, error) {
	out := make(map[domain.ModelID]struct{}, len(groups))
	if len(groups) == 0 {
		return out, nil
	}
	// 回退集里既有真实组 id，也有未分组行的伪组键（"model:<id>"）：后者的头就是它自己，
	// 直接进丢弃集合（伪组键不可能出现在 models.group_id 里）。
	real, standalone := splitStandaloneGroups(groups)
	for _, id := range standalone {
		out[domain.ModelID(id)] = struct{}{}
	}
	if len(real) == 0 {
		return out, nil
	}
	rows, err := r.q.QueryContext(ctx,
		`SELECT m.id FROM models m WHERE m.is_group_head = 1 AND m.group_id IN (`+
			placeholders(len(real))+`)`, stringArgs(real)...)
	if err != nil {
		return nil, fmt.Errorf("mariadb: head ids of groups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id domain.ModelID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("mariadb: scan head id: %w", err)
		}
		out[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: iterate head ids: %w", err)
	}
	return out, nil
}
