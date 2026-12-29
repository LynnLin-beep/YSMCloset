package search

import (
	"unicode/utf8"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
)

const (
	// MaxQueryRunes 是关键词长度上限（按归一前的字符数计）。
	MaxQueryRunes = 200
	// MaxFilterValues 是一次检索允许的筛选值总数上限（跨五个分面合计）。
	MaxFilterValues = 20
	// DefaultLimit 是未指定条数时的页大小。
	DefaultLimit = 50
	// MaxLimit 是单页条数上限。
	MaxLimit = 100
	// minPrefixRunes 是走 FTS 前缀分支的最短长度；更短的词走字面子串分支。
	minPrefixRunes = 3
)

// Parser 把原始检索请求解析成 domain.SearchSpec 的词法部分。
//
// 词法规则（设计稿 §4.1）：
//   - 归一 NFKC → casefold → 空白折叠；
//   - 只有 ASCII/拉丁词单元进 PrefixTerms（FTS5 前缀匹配）；
//   - 含 CJK 或长度 < 3 的单元进 CJKLiterals（规范化字面子串）；
//   - 查询语法字符一律当作字面/分隔符，绝不进入 FTS 语法；
//   - 一个词单元都提不出来但原始查询非空时，仍落到字面分支，避免误判为「无关键词=全量」。
//
// Parser 无可变状态，可被并发复用。
type Parser struct{}

// NewParser 构造解析器。
func NewParser() *Parser { return &Parser{} }

// Parse 解析原始关键词与分面筛选。
//
// 返回值中 After 恒为 nil：续页位置由游标编解码与调用方负责。
// 参数超限返回 domain.ErrValidation（*domain.ValidationError），
// 由 httpapi 统一映射为 422。
//
// opts 只在解析阶段应用一次，是"解析产物唯一真相"的落点：组收敛开关
// （domain.WithUngrouped，对应 `?grouped=false`）必须经这里进入 SearchSpec，
// 调用方不得在解析之后自行改 spec——否则列表条数、分面与游标的语义会各写一遍。
// 不传 opts 即默认收敛（SearchSpec.Ungrouped 零值），既有调用方无需改动。
func (p *Parser) Parse(raw string, f domain.Filters, limit int, opts ...domain.SearchOption) (domain.SearchSpec, error) {
	if utf8.RuneCountInString(raw) > MaxQueryRunes {
		return domain.SearchSpec{}, domain.NewValidation(domain.FieldError{
			Field:  "q",
			Reason: "query too long",
		})
	}

	filters, err := normalizeFilters(f)
	if err != nil {
		return domain.SearchSpec{}, err
	}

	spec := domain.SearchSpec{
		Filters: filters,
		Limit:   clampLimit(limit),
	}

	normalized := Normalize(raw)
	for _, unit := range dedupeStrings(splitUnits(normalized)) {
		if hasCJK(unit) || utf8.RuneCountInString(unit) < minPrefixRunes {
			spec.CJKLiterals = append(spec.CJKLiterals, unit)
			continue
		}
		spec.PrefixTerms = append(spec.PrefixTerms, unit)
	}

	// 纯符号/纯语法字符查询没有任何词单元：落字面分支（参数绑定），
	// 既不退化成「无条件全量」，也不产生空 FTS 表达式。
	if len(spec.PrefixTerms) == 0 && len(spec.CJKLiterals) == 0 && normalized != "" {
		spec.CJKLiterals = []string{normalized}
	}

	// 选项最后应用：它只调整解析产物里的开关，不参与词法判定。
	for _, opt := range opts {
		if opt != nil {
			opt(&spec)
		}
	}

	return spec, nil
}

// clampLimit 把页大小夹到 [1, MaxLimit]；非正值取 DefaultLimit。
func clampLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultLimit
	case limit > MaxLimit:
		return MaxLimit
	}
	return limit
}

// normalizeFilters 去重各分面取值并校验总数上限。
//
// 同一类型多选为 OR，因此组内顺序无语义；去重让 FilterHash 稳定。
func normalizeFilters(f domain.Filters) (domain.Filters, error) {
	out := domain.Filters{
		Author:    dedupeIDs(f.Author),
		Work:      dedupeIDs(f.Work),
		Character: dedupeIDs(f.Character),
		Rating:    dedupeIDs(f.Rating),
		Custom:    dedupeIDs(f.Custom),
	}
	total := len(out.Author) + len(out.Work) + len(out.Character) + len(out.Rating) + len(out.Custom)
	if total > MaxFilterValues {
		return domain.Filters{}, domain.NewValidation(domain.FieldError{
			Field:  "filters",
			Reason: "too many filter values",
		})
	}
	return out, nil
}

// dedupeIDs 保留首次出现顺序去重。
func dedupeIDs(ids []domain.TagID) []domain.TagID {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[domain.TagID]struct{}, len(ids))
	out := make([]domain.TagID, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// dedupeStrings 保留首次出现顺序去重。
func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
