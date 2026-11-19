package mariadb

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/textnorm"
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

// recomputeTerms 重算单个模型的词元（先删后插，调用方须在同一事务内）。
//
// 索引文本 = 归一后的 display_name ∪ search_key。两段都取是因为 sqlite 的 FTS5
// 同时索引 name 与 body：只要 PatchMetadata 改了显示名而 search_key 还没重算，
// 旧检索键在新旧两个适配器里都应该继续命中（避免「改名后立刻搜不到」的假象）。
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

	terms := termSetForText(textnorm.Normalize(displayName))
	if searchKey != "" {
		extra := termSetForText(textnorm.Normalize(searchKey))
		terms = mergeTerms(terms, extra)
	}

	if _, err := q.ExecContext(ctx, `DELETE FROM model_terms WHERE model_id = ?`, id); err != nil {
		return fmt.Errorf("mariadb: reindex model %s: clear: %w", id, err)
	}
	return insertTerms(ctx, q, id, terms)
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
