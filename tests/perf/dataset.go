// Package perf 是 YMM 的性能基线工具：数据集定义、数据生成、负载测量与统计。
//
// 为什么放在 tests/ 下却仍是普通（非 _test）包：cmd/ymm-bench 与 tests/perf 的
// Go 测试必须用**同一份**数据形状与同一份负载定义，否则报告里的数字和测试断言
// 会各自漂移（两个所有者）。这里只放与测试框架无关的实现，*_test.go 里做断言。
//
// 设计稿 §10「性能基线」要求：SSD、4 vCPU、8 GiB、50,000 模型/250,000 标签关联、
// 10 并发用户；预热后「关键词＋分面」p95 ≤ 300 ms。本包给出该形状的可复现数据与
// 可直接落库测量负载，实测机器规格由报告与脚本记录（不假设等于设计目标）。
package perf

import (
	"fmt"
	"math/rand"
	"sort"
	"time"

	"github.com/ysm-model-manager/ymm/internal/domain"
	"github.com/ysm-model-manager/ymm/internal/textnorm"
)

// 数据集固定形状（设计稿 §10 的验收规模）。
const (
	AuthorCount    = 30
	WorkCount      = 40
	CharacterCount = 200
	RatingCount    = 6
	CustomCount    = 20
)

// 受限标签与组的固定 ID（可见性测量依赖它们，必须稳定）。
const (
	GroupTrusted   domain.GroupID = "grp-trusted"      // 被测主体的组
	GroupOther     domain.GroupID = "grp-other"        // 另一个组（主体不在其中）
	RatingRestID   domain.TagID   = "tag-rating-adult" // 受限：仅 GroupTrusted 可读
	CustomHidden   domain.TagID   = "tag-custom-nsfw"  // 受限：仅 GroupOther 可读 → 被测主体不可见
	RootID         domain.RootID  = "root-bench"
	RestrictedPct                 = 3 // 3% 的模型带 CustomHidden（对被测主体不可见）
	AdultRatingPct                = 2 // 2% 的模型评级为受限 adult（对被测主体可见）
)

// Config 描述一次数据生成的规模与并存度。
type Config struct {
	Models        int       // 模型总数（设计目标 50000）
	Seed          int64     // 固定种子；同一 Config 生成同一份数据
	ChunkSize     int       // 每个事务写入的模型数
	Workers       int       // 并行写入的事务数
	RootPath      string    // roots.path
	WithRevisions bool      // 是否为每个模型建一个已发布 revision（更贴近真实目录）
	BaseTime      time.Time // updated_at 的锚点（最新的模型）
}

// WithDefaults 填充零值字段，保证命令行与测试传同样规模时行为一致。
func (c Config) WithDefaults() Config {
	if c.Models <= 0 {
		c.Models = 50000
	}
	if c.ChunkSize <= 0 {
		c.ChunkSize = 200
	}
	if c.Workers <= 0 {
		c.Workers = 4
	}
	if c.RootPath == "" {
		c.RootPath = "/library"
	}
	if c.BaseTime.IsZero() {
		c.BaseTime = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	}
	return c
}

// TagSpec 是一个待写入的标签。
type TagSpec struct {
	ID        domain.TagID
	Type      domain.TagType
	Name      string
	Canonical string
}

// Meta 是生成完成后落库结果的摘要（按类型给出标签 ID，供负载构造筛选）。
type Meta struct {
	Config      Config
	Authors     []domain.TagID
	Works       []domain.TagID
	Characters  []domain.TagID
	Ratings     []domain.TagID
	Customs     []domain.TagID
	Restricted  []domain.TagID // 有 tag_policies 行的标签
	PrimaryUser domain.UserID
	GroupID     domain.GroupID

	Models       int   // 实际写入模型数
	Sources      int   // 实际写入来源数
	ModelTags    int   // 实际写入标签关联数
	ModelTerms   int   // 实际写入词元数
	Revisions    int   // 实际写入 revision 数
	GenerationMS int64 // 生成耗时（毫秒）
}

// Owner 是被测主体：一个普通浏览者，属于 GroupTrusted。
func (m *Meta) Owner() domain.VisibilityFilter {
	return domain.VisibilityFilter{
		UserID:       m.PrimaryUser,
		Role:         domain.RoleViewer,
		GroupIDs:     []domain.GroupID{m.GroupID},
		PolicyEpoch:  1,
		CatalogEpoch: 1,
	}
}

// ---- 名称池 ----------------------------------------------------------------

var asciiModelWords = []string{
	"Miku", "Rin", "Sakura", "Kitsune", "Neko", "Hatsune", "Yuki", "Hikari",
	"Sora", "Kaze", "Tsuki", "Hoshi", "Mori", "Umi", "Yama", "Kawa",
	"Ame", "Niji", "Hana", "Tora", "Ryuu", "Kuma", "Usagi", "Tanuki",
	"Shiro", "Kuro", "Akane", "Midori", "Aoi", "Murasaki", "Fubuki", "Haru",
	"Natsu", "Aki", "Fuyu", "Asa", "Yoru", "Taiyo", "Kumo", "Ishi",
	"Hasu", "Take", "Matsu", "Suzu", "Kane", "Tama", "Hina", "Momo",
	"Ichigo", "Ring", "Mikan", "Yuzu", "Kuri", "Nashi", "Ume", "Kiku",
	"Fuji", "Ayame", "Sumire", "Botan",
}

// asciiNameWords 是作者/作品用的英文名（与模型名前缀分开，避免「按作者筛选」
// 与「按关键词前缀」在词元上互相污染而导致选择性失真）。
var asciiAuthorStems = []string{
	"Kitsune", "Nekoya", "Studio Aoi", "Fubuki Works", "Tsukimi", "Hoshizora",
	"Akatsuki", "Midorikawa", "Yoru Lab", "Sakurazaka", "Inariya", "Momonoki",
	"Shirakawa", "Hanamichi", "Kazaguruma",
}

var asciiWorkStems = []string{
	"Sakura Chronicle", "Neko no Uta", "Sky Garden", "Moonlit Alley", "Neon Harbor",
	"Paper Lantern", "Silent Temple", "Blue Highway", "Iron Bloom", "Quiet Rain",
	"Golden Field", "Winter Lullaby", "Star Ferry", "Velvet Night", "Glass Bell",
	"Hollow Crown", "Amber Coast", "Lazy Sunday", "Deep Forest", "Silver Line",
}

var cjkCharacters = []string{
	"初音ミク", "鏡音リン", "桜", "月", "星", "雪", "風", "光", "宙", "狐",
	"猫", "犬", "兎", "熊", "虎", "龍", "雫", "雨", "虹", "花",
	"森", "海", "山", "川", "空", "雲", "石", "蓮", "竹", "松",
	"鈴", "金", "玉", "雛", "桃", "苺", "蜜柑", "柚", "栗", "梨",
	"梅", "菊", "藤", "菖蒲", "菫", "牡丹", "朝", "夜", "太陽", "月影",
}

var cjkModifiers = []string{"", "小", "大", "真", "白"}

var cjkAuthorStems = []string{
	"星野工房", "月見制作", "白雪スタジオ", "青空工房", "霧雨社", "灯音スタジオ",
	"桜坂工房", "風待ち舎", "山猫社", "雫音工房", "遠野スタジオ", "葉月制作",
	"水無月工房", "夜汽車社", "春風舎",
}

var cjkWorkStems = []string{
	"桜の物語", "猫の歌", "空中庭園", "月光横丁", "音の港", "紙灯籠",
	"静かな寺", "青いハイウェイ", "鉄の花", "静かな雨", "黄金の野", "冬の子守唄",
	"星の渡し", "夜のビロード", "硝子の鐘", "冠の城", "琥珀の岸", "日曜の昼",
	"深い森", "銀の線",
}

var customNames = []string{
	"fantasy", "cyberpunk", "mecha", "idol", "school", "summer", "winter",
	"kemonomimi", "retro", "chibi", "和风", "赛博", "机甲", "偶像", "校园",
	"夏日", "冬日", "兽耳", "复古", "Q版",
}

var ratingNames = []string{"general", "all ages", "teen", "mature", "adult", "unrated"}

// BuildTags 返回固定形状的全部标签定义（顺序稳定）。
//
// 200 个角色标签 = 50 个 CJK 名词 × 5 个修饰前缀（含空串），保证名字不重复且
// 都含 CJK 字符——这样「CJK 二元组」查询路径在数据里有真实命中。
func BuildTags() []TagSpec {
	out := make([]TagSpec, 0, AuthorCount+WorkCount+CharacterCount+RatingCount+CustomCount)

	add := func(id domain.TagID, typ domain.TagType, name string) {
		out = append(out, TagSpec{ID: id, Type: typ, Name: name, Canonical: textnorm.Normalize(name)})
	}

	for i := 0; i < AuthorCount; i++ {
		var name string
		if i < len(asciiAuthorStems) {
			name = asciiAuthorStems[i]
		} else {
			name = cjkAuthorStems[i-len(asciiAuthorStems)]
		}
		add(domain.TagID(fmt.Sprintf("tag-author-%03d", i)), domain.TagAuthor, name)
	}
	for i := 0; i < WorkCount; i++ {
		var name string
		if i < len(asciiWorkStems) {
			name = asciiWorkStems[i]
		} else {
			name = cjkWorkStems[i-len(asciiWorkStems)]
		}
		add(domain.TagID(fmt.Sprintf("tag-work-%03d", i)), domain.TagWork, name)
	}
	for i := 0; i < CharacterCount; i++ {
		base := cjkCharacters[i%len(cjkCharacters)]
		mod := cjkModifiers[i/len(cjkCharacters)]
		add(domain.TagID(fmt.Sprintf("tag-char-%03d", i)), domain.TagCharacter, mod+base)
	}
	for i := 0; i < RatingCount; i++ {
		// 第 5 个（adult）是受限评级，ID 固定在 RatingRestID 上。
		id := domain.TagID(fmt.Sprintf("tag-rating-%03d", i))
		if ratingNames[i] == "adult" {
			id = RatingRestID
		}
		add(id, domain.TagRating, ratingNames[i])
	}
	for i := 0; i < CustomCount; i++ {
		add(domain.TagID(fmt.Sprintf("tag-custom-%03d", i)), domain.TagCustom, customNames[i])
	}
	// 第 21 个自定义标签是受限标签（ID 固定为 CustomHidden），只授权给 GroupOther：
	// 带它的模型对 GroupTrusted 主体不可见，用来证明可见性过滤真的在起作用。
	add(CustomHidden, domain.TagCustom, "nsfw")
	return out
}

// Ratings 返回评级标签 ID（按 ratingNames 顺序），adult 固定为 RatingRestID。
func Ratings() []domain.TagID {
	out := make([]domain.TagID, RatingCount)
	for i := 0; i < RatingCount; i++ {
		out[i] = domain.TagID(fmt.Sprintf("tag-rating-%03d", i))
		if ratingNames[i] == "adult" {
			out[i] = RatingRestID
		}
	}
	return out
}

// ModelName 返回第 i 个模型的显示名（确定性，不受并发写顺序影响）。
//
// 形状："<ASCII 词> <CJK 名> <4 位序号>"，例如 "Sakura 小桜 0042"。
// 这样同一份数据同时具备：ASCII 词前缀（≥3 字符走 PrefixTerms）、CJK 名字
// （走二元组字面路径）、单字（如 "狐"）、以及长数字词。
func ModelName(cfg Config, i int) string {
	word := asciiModelWords[i%len(asciiModelWords)]
	base := cjkCharacters[(i/len(asciiModelWords))%len(cjkCharacters)]
	mod := cjkModifiers[(i/len(asciiModelWords))%len(cjkModifiers)]
	return fmt.Sprintf("%s %s%s %04d", word, mod, base, i)
}

// ModelID 返回第 i 个模型的不透明 ID。
func ModelID(i int) domain.ModelID { return domain.ModelID(fmt.Sprintf("model-%07d", i)) }

// SourceID 返回第 i 个模型的来源 ID。
func SourceID(i int) domain.SourceID { return domain.SourceID(fmt.Sprintf("src-%07d", i)) }

// Shape 是单个模型在数据集中的确定性归属（标签、时间戳、是否受限）。
type Shape struct {
	Index     int
	ID        domain.ModelID
	SourceID  domain.SourceID
	Name      string
	UpdatedAt time.Time
	Author    domain.TagID
	Work      domain.TagID
	Chars     []domain.TagID
	Rating    domain.TagID
	Customs   []domain.TagID // 0 或 1 个普通自定义标签
	Hidden    bool           // 带 CustomHidden（被测主体不可见）
}

// ShapeOf 计算第 i 个模型的归属。用 per-model 派生的种子，保证与写入顺序无关。
func ShapeOf(cfg Config, i int) Shape {
	rng := rand.New(rand.NewSource(cfg.Seed + int64(i)*7919))
	s := Shape{
		Index:    i,
		ID:       ModelID(i),
		SourceID: SourceID(i),
		Name:     ModelName(cfg, i),
		// updated_at 每个模型相差 1 分钟：稳定排序 (updated_at DESC, id ASC) 下
		// 顺序唯一，深翻页游标不会因为并列值产生歧义。
		UpdatedAt: cfg.BaseTime.Add(-time.Duration(i) * time.Minute),
		Author:    domain.TagID(fmt.Sprintf("tag-author-%03d", rng.Intn(AuthorCount))),
		Work:      domain.TagID(fmt.Sprintf("tag-work-%03d", rng.Intn(WorkCount))),
	}
	// 两个不同的角色标签（设计稿 §4.1：作品与角色可多值）。
	c1 := rng.Intn(CharacterCount)
	c2 := (c1 + 1 + rng.Intn(CharacterCount-1)) % CharacterCount
	s.Chars = []domain.TagID{
		domain.TagID(fmt.Sprintf("tag-char-%03d", c1)),
		domain.TagID(fmt.Sprintf("tag-char-%03d", c2)),
	}
	// 评级：general 为主，adult 为受限评级（对被测主体可见，用于覆盖策略分支）。
	roll := rng.Intn(100)
	switch {
	case roll < 60:
		s.Rating = Ratings()[0] // general
	case roll < 80:
		s.Rating = Ratings()[2] // teen
	case roll < 90:
		s.Rating = Ratings()[3] // mature
	case roll < 98:
		s.Rating = Ratings()[1] // all ages
	default:
		s.Rating = RatingRestID // adult（受限但主体在允许组）
	}
	if rng.Intn(100) < 10 {
		s.Customs = []domain.TagID{domain.TagID(fmt.Sprintf("tag-custom-%03d", rng.Intn(CustomCount)))}
	}
	if rng.Intn(100) < RestrictedPct {
		s.Hidden = true
		s.Customs = append(s.Customs, CustomHidden)
	}
	return s
}

// TagIDs 返回该模型要写入的全部标签 ID（写入顺序稳定）。
func (s Shape) TagIDs() []domain.TagID {
	out := make([]domain.TagID, 0, 5)
	out = append(out, s.Author, s.Work)
	out = append(out, s.Chars...)
	out = append(out, s.Rating)
	out = append(out, s.Customs...)
	return out
}

// ExpectedModelTags 返回按 Shape 规则预期的标签关联总数（用于校验生成结果）。
func ExpectedModelTags(cfg Config) int {
	n := 0
	for i := 0; i < cfg.Models; i++ {
		n += len(ShapeOf(cfg, i).TagIDs())
	}
	return n
}

// Sorted 返回排序后的副本（用于稳定的日志与断言输出）。
func Sorted(ids []domain.TagID) []domain.TagID {
	out := append([]domain.TagID(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
