package domain

import "time"

// SearchSpec 是已解析的检索请求。原始关键词由 search 包解析为词法单元，
// 持久层只消费解析结果，不解释原始字符串。
//
// 固定排序为 updated_at DESC, model_id ASC；除非 Ungrouped 为真，否则先按组收敛。
type SearchSpec struct {
	// PrefixTerms 是 FTS5 前缀匹配单元（已 NFKC + casefold）。
	PrefixTerms []string `json:"prefixTerms"`
	// CJKLiterals 是走字面子串分支的单元（中文、日文、短词）。
	CJKLiterals []string `json:"cjkLiterals"`
	// Filters 是分面筛选；同一类型多选为 OR，类型间为 AND。
	Filters Filters `json:"filters"`
	// Limit 是期望条数；持久层返回 Limit+1 条以便判断是否还有下一页。
	Limit int
	// AfterPublished 是游标位置；nil 表示从头开始。
	After *CursorPosition
	// Ungrouped 为 true 时持久层**不做组收敛**，逐版本返回（对应查询参数
	// `?grouped=false`，解析时取反：参数 grouped 是正向语义，字段是反向布尔）。
	//
	// 为什么用反向布尔：零值必须是"收敛"（默认行为）。若定义成 Grouped bool，
	// 任何忘记赋值的构造点（测试、内部调用、新加的用例）都会静默退化成逐版本，
	// 让列表条数与分面、游标语义一起漂移——这是 fail-open 方向的默认值，不可接受。
	Ungrouped bool

	// SkipFacets 让持久层**不计算分面**（不发明细分面查询），Facets 返回零值。
	//
	// 为什么它不在这里带 JSON tag、也不由 HTTP 查询参数赋值：它是
	// **分面/总数缓存**（设计稿 §10）的读路径产物，由缓存层在"命中"时置真，
	// 不是请求参数。加到 SearchSpec 而不是另开一个方法，是为了让"跳过什么"
	// 与可见集、筛选、收敛模式走**同一份解析产物**——另开签名会让适配器多一份
	// 与 SearchSpec 平行、必然漂移的条件集合。
	//
	// 零值 false = 照常计算，任何漏改的调用点（测试、tools、未来新用例）都退回
	// 完整检索，不会静默少算分面（fail-closed 方向）。
	SkipFacets bool
	// SkipTotal 让持久层**不计算总数**（不发 COUNT 查询，也不用 COUNT(*) OVER ()
	// 的窗口列），TotalEstimate 返回零值。
	//
	// 与 SkipFacets 同一裁决（缓存读路径产物、无 JSON tag、零值 = 照常计算）。
	// 两者分开而不是合成一个 SkipCounts：命中路径确实同时置真（见 app/searchcache.go），
	// 但分面与总数在适配器里是**两条**不同的 SQL（五条分面查询 + 一次计数/一个窗口列），
	// 分开声明才能用 SQL 形状断言分别钉住"那一条确实没发"。
	SkipTotal bool
}

// SearchOption 是解析检索请求时的可选调整项（只由 QueryPlanner.Parse 消费）。
//
// 为什么用选项而不是给 Parse 加一个裸 bool 参数：`?grouped` 只是第一个这样的开关，
// 裸 bool 一旦多起来，调用点会变成一长串无名实参；选项让"哪个开关"在调用点自证，
// 且既有调用方（tests/perf、tests/parity 等）不必跟着改签名。
type SearchOption func(*SearchSpec)

// WithUngrouped 让持久层跳过组收敛，逐版本返回（对应查询参数 `grouped=false`）。
//
// 参数是"反向"语义（true = 不收敛），与 SearchSpec.Ungrouped 一致：零值必须是收敛，
// 任何漏传选项的调用点都退回默认收敛，而不是静默变成逐版本（fail-closed）。
func WithUngrouped(ungrouped bool) SearchOption {
	return func(s *SearchSpec) { s.Ungrouped = ungrouped }
}

// Filters 是分面筛选集合，每个类型是标签 ID 的 OR 集合。
type Filters struct {
	Author    []TagID `json:"author,omitempty"`
	Work      []TagID `json:"work,omitempty"`
	Character []TagID `json:"character,omitempty"`
	Rating    []TagID `json:"rating,omitempty"`
	Custom    []TagID `json:"custom,omitempty"`
}

// IsEmpty 报告是否没有任何分面筛选。
func (f Filters) IsEmpty() bool {
	return len(f.Author) == 0 && len(f.Work) == 0 && len(f.Character) == 0 &&
		len(f.Rating) == 0 && len(f.Custom) == 0
}

// ForType 返回某个类型已选标签。
func (f Filters) ForType(t TagType) []TagID {
	switch t {
	case TagAuthor:
		return f.Author
	case TagWork:
		return f.Work
	case TagCharacter:
		return f.Character
	case TagRating:
		return f.Rating
	case TagCustom:
		return f.Custom
	}
	return nil
}

// CursorPosition 是稳定排序下的续页位置。
type CursorPosition struct {
	UpdatedAtMicro int64   `json:"updatedAtMicro"`
	ModelID        ModelID `json:"modelId"`
	// FilterHash 绑定筛选条件：条件变化后旧游标必须失效。
	FilterHash string `json:"filterHash"`
	// UserID 绑定用户：换用户或撤权后旧游标必须失效。
	UserID string `json:"userId"`
	// PolicyEpoch / CatalogEpoch 绑定目录与策略代次。
	PolicyEpoch  int64 `json:"policyEpoch"`
	CatalogEpoch int64 `json:"catalogEpoch"`

	// Offset 是"续页第一行在**代表 id 快照**里的下标减一"，即游标那次排序里的行号
	// （设计稿 §11.3）。零值 = 没有提示（`omitempty`，客户端无感：游标始终是不透明串）。
	//
	// 为什么是**提示**而不是权威：快照会被 TTL 淘汰、会被 LRU 挤掉、会被代次换掉，
	// 游标里的下标只在"同一份快照"内有效。命中路径因此必须先核对快照里该下标的
	// (updatedAt, id) 是否就是这个游标，不一致就回退到有序定位（见
	// app/searchcache.go 的 idSnapshot.locate）。把它当权威的话，一次缓存淘汰就会
	// 让翻页静默跳到错误的行——那比慢几十微秒贵得多。
	//
	// 为什么放这里而不是单独一个 map[cursor]offset：游标本来就随响应发给客户端、
	// 随请求回来，缓存侧不必再维护一张"游标 → 下标"的无限增长表。
	Offset int `json:"offset,omitempty"`
}

// FacetLimit 是**单个分面类型**返回的计数条目上限（防止自定义标签过多时无界返回）。
//
// 为什么放在 domain 而不是各适配器里各写一个常量：分面现在有两条实现路径——适配器里的
// SQL 聚合，以及无分面筛选时应用层的单遍聚合（设计稿 §13.2）。两条路径必须给出**逐字段
// 相等**的结果（含截断），上限只能有一个定义；各自写一个 200 就会在某次调整后一条改、
// 一条没改，表现为"翻到某个标签多的库时分面条数忽然不一样"。
const FacetLimit = 200

// FacetCount 是分面计数条目。
type FacetCount struct {
	TagID TagID   `json:"tagId"`
	Type  TagType `json:"type"`
	Name  string  `json:"name"`
	Count int     `json:"count"`
}

// Facets 是五个分面的计数结果。
type Facets struct {
	Author    []FacetCount `json:"author"`
	Work      []FacetCount `json:"work"`
	Character []FacetCount `json:"character"`
	Rating    []FacetCount `json:"rating"`
	Custom    []FacetCount `json:"custom"`
}

// ForType 返回某个分面的计数。
func (f Facets) ForType(t TagType) []FacetCount {
	switch t {
	case TagAuthor:
		return f.Author
	case TagWork:
		return f.Work
	case TagCharacter:
		return f.Character
	case TagRating:
		return f.Rating
	case TagCustom:
		return f.Custom
	}
	return nil
}

// SearchResult 是检索结果页。
type SearchResult struct {
	Items         []ModelSummary `json:"items"`
	Facets        Facets         `json:"facets"`
	NextCursor    string         `json:"nextCursor,omitempty"`
	TotalEstimate int            `json:"totalEstimate"`
	PolicyEpoch   int64          `json:"policyEpoch"`
}

// TagSuggestion 是自动补全条目，只能来自当前用户可见集合。
type TagSuggestion struct {
	TagID TagID   `json:"tagId"`
	Type  TagType `json:"type"`
	Name  string  `json:"name"`
	Count int     `json:"count"`
}

// ReviewItem 是待审队列条目。无相应组权限时只暴露不透明任务 ID 与状态。
type ReviewItem struct {
	RevisionID   RevisionID    `json:"revisionId"`
	ModelID      ModelID       `json:"modelId"`
	DisplayName  string        `json:"displayName,omitempty"`
	State        ModelState    `json:"state"`
	FormatFamily string        `json:"formatFamily,omitempty"`
	Capability   CapabilitySet `json:"capability"`
	Diagnostics  []Diagnostic  `json:"diagnostics,omitempty"`
	Redacted     bool          `json:"redacted"`
	// Version 是候选版本的当前版本号，供 PATCH /admin/reviews/{rev} 的 If-Match 使用。
	// 客户端必须原样回传；用其它版本号提交会被 412 拒绝。
	Version     int64     `json:"version"`
	SubmittedAt time.Time `json:"submittedAt"`
	// UpdatedAt 是队列的**排序键**（`updated_at DESC, id ASC`），也用于续页游标。
	//
	// 为什么必须暴露它：`/admin/reviews` 接受 cursor 却从不回传续页游标时，管理界面只能
	// 一页到头（最早的待审条目永远不出现，看起来像"没人提交"）。要回传游标就得知道
	// 最后一行的排序键，而 SubmittedAt 是 revision 的 created_at，不是排序键。
	UpdatedAt time.Time `json:"updatedAt"`
}
