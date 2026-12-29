package mariadb

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/textnorm"
)

// 本文件是 MariaDB 侧的「检索索引」实现：没有 FTS5，用词元表 model_terms 承载。
//
// 只索引**归一后的显示名**（以及 search_key，见 recomputeTerms），
// 与 sqlite 适配器的 models_fts(name=display_name, body=search_key) 等价。
// 标签名不进关键词索引：标签走分面筛选（设计稿 §4.1「名称保留原文；检索键做 NFKC、
// Unicode case fold 和空白归一」+ 分面语义）。标签检索是未来特性，
// **若要加必须两个适配器同时加**，否则跨适配器一致性（同一批数据分别灌 sqlite 与
// mariadb 断言结果集合相同）会立刻破裂。
//
// 词元派生规则（与 sqlite 的 FTS5 前缀 + CJK LIKE 反推对齐）：
//
//  1. 按 FTS5 unicode61 的同类切分（字母/数字/组合符号为词字符，其余为分隔符）切出词；
//  2. 每个词写入三类词元：
//     - 整词：承载「词首前缀」查询（term LIKE 'w%'）；
//     - 每个 1-gram：承载 sqlite 里 len<3 走 LIKE 的短词查询（"狐"、"ab"）；
//     - 每个相邻 2-gram：承载字面包含（CJK 无分词，用二元组近似子串）。
//  3. 查询侧：ASCII 前缀词 → term LIKE 'w%'；CJK/短词字面 → 逐 2-gram 必须存在。
//
// 已知偏差（有意识的取舍，见 TestKnownDeviationCrossWordBigram）：
// 二元组无法表达「同一个词内连续」。模型若同时含「一二」与「二三」两个**不同词**，
// 查询「一二三」会误命中（其 2-gram 集合 {一二,二三} 都能找到），而 sqlite 的
// LIKE '%一二三%' 不会；同一二元组重复出现时也只检查一次（查询「哈哈哈」只要求
// 存在「哈哈」，会命中只有一个「哈哈」的模型）。反向（漏命中）不会发生：查询的
// 每个 2-gram 都必须在模型里连续出现过。要消除该偏差只能引入真正的分词器或另存
// n-gram 位置，代价远超收益。

// reindexBatch 是 ReindexAll 的批大小：限制单个事务的持锁时间与内存。
const reindexBatch = 500

// maxTermRunes 是词元长度上限，与 model_terms.term VARCHAR(255) 对齐。
const maxTermRunes = 255

// isWordRune 与 internal/search/normalize.go 的 isWordRune 同义：
// 字母、数字与组合符号是词字符，其余（含 - * " ( ) : 与空白）都是分隔符。
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

// splitWords 把一段文本切成词（只保留词字符组成的极大连续段）。
func splitWords(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if isWordRune(r) {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// termSetForText 返回一段（已归一的）文本对应的词元集合：整词 + 1-gram + 相邻 2-gram。
//
// 返回值去重且按字典序排列，便于稳定批量写入与测试比较。
func termSetForText(normalized string) []string {
	seen := map[string]struct{}{}
	add := func(term string) {
		if term == "" {
			return
		}
		if r := []rune(term); len(r) > maxTermRunes {
			// 超长单词（>255 字符）截断：列宽所限，且这类名字本身已经不适合关键词检索。
			term = string(r[:maxTermRunes])
		}
		seen[term] = struct{}{}
	}
	for _, word := range splitWords(normalized) {
		runes := []rune(word)
		add(word) // 整词：词首前缀查询
		for _, r := range runes {
			add(string(r)) // 1-gram：短词/单字查询
		}
		for i := 0; i+1 < len(runes); i++ {
			add(string(runes[i : i+2])) // 2-gram：字面包含
		}
	}
	out := make([]string, 0, len(seen))
	for term := range seen {
		out = append(out, term)
	}
	// 排序只为稳定性（写入顺序不影响检索）。
	sortStrings(out)
	return out
}

// sortStrings 只是 sort.Strings 的别名：保持调用点语义清晰，并让输出确定。
func sortStrings(s []string) { sort.Strings(s) }

// termsForRow 是「词元 = f(当前行)」的唯一实现：归一后的 display_name ∪ search_key。
//
// 两段都取是因为 sqlite 的 FTS5 同时索引 name 与 body：只要 PatchMetadata 改了
// 显示名而 search_key 还没重算，旧检索键在新旧两个适配器里都应该继续命中
// （避免「改名后立刻搜不到」的假象）。
//
// 单独成一个函数而不是内联进 recomputeTerms：差集重写要拿它跟"表里现有的"对比，
// 而"应该是什么"必须只有一处定义（两边各写一遍迟早会漂）。
func termsForRow(displayName, searchKey string) []string {
	terms := termSetForText(textnorm.Normalize(displayName))
	if searchKey != "" {
		terms = mergeTerms(terms, termSetForText(textnorm.Normalize(searchKey)))
	}
	return terms
}

// readExistingTerms 读出该模型当前的词元，按字典序（utf8mb4_bin 的 ORDER BY 与
// Go 的字符串比较同为字节序，因此可以直接与 termsForRow 的结果逐项对比、求差集）。
func readExistingTerms(ctx context.Context, q querier, id domain.ModelID) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT term FROM model_terms WHERE model_id = ? ORDER BY term ASC`, id)
	if err != nil {
		return nil, fmt.Errorf("mariadb: reindex model %s: read terms: %w", id, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var term string
		if err := rows.Scan(&term); err != nil {
			return nil, fmt.Errorf("mariadb: reindex model %s: scan term: %w", id, err)
		}
		out = append(out, term)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mariadb: reindex model %s: iterate terms: %w", id, err)
	}
	return out, nil
}

// recomputeTerms 让词元表等于「按当前行重算的结果」（调用方须在同一事务内）。
//
// 不变量没变（词元恒等于 f(当前行)），变的是**达到它的写量**：先读出表里现有的，
// 与目标集合求差，只写差集；两者相同则一条写语句都不发。
//
// 为什么不能继续"先删后插"（2026-11-30，真实死锁现场）：
//
//   - `DELETE FROM model_terms WHERE model_id = ?` 会在这段 PK 区间上加 next-key
//     锁（锁住区间**以及两侧的间隙**），随后 INSERT 又要在索引尾部要 insert
//     intention 锁。两个事务各自删插相邻 model_id 时，正是"你的间隙里有我要插的
//     行、我的记录锁挡住你的插入"，InnoDB 直接判 1213；
//   - 更糟的是这段重写在**根本不需要**的场合也在发生：只改标签/备注（词元集不变）、
//     `reindexTagModels`（标签本就不进词元表，见文件头）、名字没变的重扫。实测
//     一次标签编辑会重写约 200 行词元（两棵索引各一次），全属空转；
//   - 空转的删插还抬高 1213 的概率：`WithTx` 的三次尝试在这种"每次都整段重来"的
//     模式下一撞到底（ysmcloset-bench gen：4 写手、200 模型/事务，约 2600 个模型处稳定复现）。
//
// 因此：**读一遍、比对、无变化就直接返回**（零写、零锁，只剩一次覆盖索引区间读）。
// 这是"确认无变化"，不是"跳过维护"——若表里已经漂移（历史 bug、半截回滚），比对
// 会发现不等并照常修回去。
func recomputeTerms(ctx context.Context, q querier, id domain.ModelID) error {
	var displayName, searchKey string
	err := q.QueryRowContext(ctx,
		`SELECT display_name, search_key FROM models WHERE id = ?`, id).Scan(&displayName, &searchKey)
	if err != nil {
		if errNotFound(err) {
			return domain.ErrNotFound
		}
		return fmt.Errorf("mariadb: reindex model %s: %w", id, err)
	}

	want := termsForRow(displayName, searchKey)
	have, err := readExistingTerms(ctx, q, id)
	if err != nil {
		return err
	}
	removed, added := diffTermSets(have, want)
	if len(removed) == 0 && len(added) == 0 {
		return nil
	}
	if len(removed) > 0 {
		if err := deleteTerms(ctx, q, id, removed); err != nil {
			return err
		}
	}
	if len(added) > 0 {
		if err := insertTerms(ctx, q, id, added); err != nil {
			return err
		}
	}
	return nil
}

// diffTermSets 求两个**已排序**词元集合的差集：removed = have−want、added = want−have。
func diffTermSets(have, want []string) (removed, added []string) {
	i, j := 0, 0
	for i < len(have) && j < len(want) {
		switch {
		case have[i] == want[j]:
			i++
			j++
		case have[i] < want[j]:
			removed = append(removed, have[i])
			i++
		default:
			added = append(added, want[j])
			j++
		}
	}
	removed = append(removed, have[i:]...)
	added = append(added, want[j:]...)
	return removed, added
}

// deleteTerms 按**精确键**删除词元（每批 termBatch 个）。
//
// 用 `model_id = ? AND term IN (...)` 而不是 `WHERE model_id = ?`：后者要扫整段
// 区间（并给区间加 next-key 锁），前者对每个存在的 term 只做一次主键点查——
// 差集通常很小（改名只涉及几个词），点查的锁足迹也就只覆盖真正要删的行。
func deleteTerms(ctx context.Context, q querier, id domain.ModelID, terms []string) error {
	const termBatch = 200
	for start := 0; start < len(terms); start += termBatch {
		end := start + termBatch
		if end > len(terms) {
			end = len(terms)
		}
		chunk := terms[start:end]
		var b strings.Builder
		b.WriteString(`DELETE FROM model_terms WHERE model_id = ? AND term IN (`)
		b.WriteString(placeholders(len(chunk)))
		b.WriteString(`)`)
		args := make([]any, 0, len(chunk)+1)
		args = append(args, string(id))
		for _, term := range chunk {
			args = append(args, term)
		}
		if _, err := q.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("mariadb: reindex model %s: delete stale terms: %w", id, err)
		}
	}
	return nil
}

// insertTerms 批量写入词元（每批 termBatch 行），幂等。
func insertTerms(ctx context.Context, q querier, id domain.ModelID, terms []string) error {
	const termBatch = 200
	for start := 0; start < len(terms); start += termBatch {
		end := start + termBatch
		if end > len(terms) {
			end = len(terms)
		}
		chunk := terms[start:end]
		var b strings.Builder
		b.WriteString(`INSERT INTO model_terms (model_id, term) VALUES `)
		args := make([]any, 0, len(chunk)*2)
		for i, term := range chunk {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("(?, ?)")
			args = append(args, string(id), term)
		}
		b.WriteString(` ON DUPLICATE KEY UPDATE model_id = model_id`)
		if _, err := q.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("mariadb: index model %s: %w", id, err)
		}
	}
	return nil
}

// mergeTerms 合并两个已排序去重的词元集合。
func mergeTerms(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, term := range list {
			if _, ok := seen[term]; ok {
				continue
			}
			seen[term] = struct{}{}
			out = append(out, term)
		}
	}
	sortStrings(out)
	return out
}

// reindexTagModels 重算引用了某个标签的全部模型的词元。
//
// 标签当前不进词元表（见文件头），因此这里严格来说是 no-op；保留它是为了防止
// 「将来把标签纳入索引时漏掉改名/合并路径」——两条路径都在同一事务内调用它。
func reindexTagModels(ctx context.Context, q querier, tagID domain.TagID) error {
	rows, err := q.QueryContext(ctx,
		`SELECT model_id FROM model_tags WHERE tag_id = ? ORDER BY model_id ASC`, tagID)
	if err != nil {
		return fmt.Errorf("mariadb: reindex tag %s: %w", tagID, err)
	}
	ids := []domain.ModelID{}
	for rows.Next() {
		var id domain.ModelID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("mariadb: reindex tag %s: %w", tagID, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("mariadb: reindex tag %s: %w", tagID, err)
	}
	rows.Close()
	for _, id := range ids {
		if err := recomputeTerms(ctx, q, id); err != nil {
			return err
		}
	}
	return nil
}

// literalTerms 把查询里的字面单元（CJKLiterals / 短词）转成「必须同时存在」的词元集合。
//
// 返回 (nil,true) 表示该单元应被忽略（空串）；(nil,false) 表示条件不可满足——
// 单元里含非词字符（如 "%"、"mik*"），词元表只含词字符及其 n-gram，无法表达这种
// 字面包含；sqlite 侧对应的 LIKE 也做了通配符转义，在这些输入上同样无命中。
func literalTerms(lit string) ([]string, bool) {
	lit = strings.TrimSpace(lit)
	if lit == "" {
		return nil, true
	}
	for _, r := range lit {
		if !isWordRune(r) {
			return nil, false
		}
	}
	runes := []rune(lit)
	if len(runes) == 1 {
		return []string{lit}, true
	}
	out := make([]string, 0, len(runes)-1)
	for i := 0; i+1 < len(runes); i++ {
		out = append(out, string(runes[i:i+2]))
	}
	return out, true
}
