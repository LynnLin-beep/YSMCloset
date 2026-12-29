package perf

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/LynnLin-beep/YSMCloset/internal/domain"
	"github.com/LynnLin-beep/YSMCloset/internal/persistence/mariadb"
)

// LoadMeta 从已灌好数据的基准库重建 Meta。
//
// run/explain 不依赖上一次 gen 的内存状态：库里的标签 ID、组、用户才是事实，
// 从库读回来还能顺带校验「数据集形状是否符合预期」，避免拿错库跑出好看的数字。
func LoadMeta(ctx context.Context, dsn string) (*Meta, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	meta := &Meta{PrimaryUser: "user-bench-viewer", GroupID: GroupTrusted}
	rows, err := db.QueryContext(ctx, `SELECT id, type, name, canonical FROM tags ORDER BY type, id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			id, typ, name, canonical string
		)
		if err := rows.Scan(&id, &typ, &name, &canonical); err != nil {
			rows.Close()
			return nil, err
		}
		tid := domain.TagID(id)
		switch domain.TagType(typ) {
		case domain.TagAuthor:
			meta.Authors = append(meta.Authors, tid)
		case domain.TagWork:
			meta.Works = append(meta.Works, tid)
		case domain.TagCharacter:
			meta.Characters = append(meta.Characters, tid)
		case domain.TagRating:
			meta.Ratings = append(meta.Ratings, tid)
		case domain.TagCustom:
			meta.Customs = append(meta.Customs, tid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(meta.Authors) == 0 || len(meta.Works) == 0 || len(meta.Characters) == 0 {
		return nil, fmt.Errorf("基准库里没有标签数据（先跑 gen）")
	}

	prows, err := db.QueryContext(ctx, `SELECT tag_id FROM tag_policies ORDER BY tag_id`)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var id string
		if err := prows.Scan(&id); err != nil {
			prows.Close()
			return nil, err
		}
		meta.Restricted = append(meta.Restricted, domain.TagID(id))
	}
	prows.Close()

	var (
		models, revisions, tags, terms, groups, grouped int
	)
	counts := []struct {
		query string
		dst   *int
	}{
		{`SELECT COUNT(*) FROM models`, &models},
		{`SELECT COUNT(*) FROM model_revisions`, &revisions},
		{`SELECT COUNT(*) FROM model_tags`, &tags},
		{`SELECT COUNT(*) FROM model_terms`, &terms},
		// 「有组库 vs 无组库」必须在 run 的输出里就能看出来：否则同一份报告里
		// 两组数字可能来自不同形状的库而读者无从分辨。
		{`SELECT COUNT(*) FROM model_groups`, &groups},
		{`SELECT COUNT(*) FROM models WHERE group_id IS NOT NULL`, &grouped},
	}
	for _, c := range counts {
		if err := db.QueryRowContext(ctx, c.query).Scan(c.dst); err != nil {
			return nil, fmt.Errorf("perf: %s: %w", c.query, err)
		}
	}
	meta.Models, meta.Revisions, meta.ModelTags, meta.ModelTerms = models, revisions, tags, terms
	meta.Groups, meta.GroupedModels = groups, grouped
	meta.Config = Config{Models: models, Seed: 42}.WithDefaults()
	meta.Config.Models = models
	return meta, nil
}

// Trace 是一条被诊断的 SQL 及其执行计划。
type Trace struct {
	Label        string  `json:"label"`
	SQL          string  `json:"sql"`
	QueryTimeMS  float64 `json:"queryTimeMs"`
	RowsSent     int64   `json:"rowsSent"`
	RowsExamined int64   `json:"rowsExamined"`
	Explain      string  `json:"explain"`
	Analyze      string  `json:"analyze,omitempty"`
}

// ExplainSlowQueries 用 MariaDB 的 slow log 抓「仓储真正发出去的 SQL」，再对它们
// 逐个 EXPLAIN。
//
// 为什么不自己拼一份等价 SQL 去做 EXPLAIN：那等于在报告里分析一条**另一条**语句。
// 检索 SQL 由 searchWhere/visibleClause 动态拼接（分面跳过、游标、IN 列表长度都会变），
// 手工复制必然漂移。这里让数据库自己记录，再从记录里取。
//
// 参数传输：测量路径用二进制协议（驱动默认的预处理语句），slow_log 里留下的是带
// `?` 的文本，无法直接 EXPLAIN。因此诊断这一段单独用 interpolateParams=true 的连接
// 重跑一遍（同一份 SQL 文本、同一组参数值，只是把参数内联成字面量），再 EXPLAIN。
// 这只影响诊断，不影响报告里的延迟数字。
//
// ungrouped 为 true 时采样 `?grouped=false`（逐版本）的语句：收敛与逐版本在 50k 上的
// 瓶颈不同（一个多一次 DISTINCT 组键聚合，一个多一次 50k 行排序），诊断要能分别看。
func ExplainSlowQueries(ctx context.Context, adminDSN, dsn string, db *mariadb.DB, meta *Meta, ungrouped bool) ([]Trace, error) {
	if adminDSN == "" {
		return nil, fmt.Errorf("explain 需要 -admin-dsn / YSMCLOSET_DB_ADMIN_DSN（slow_log 是 mysql 库的表）")
	}
	admin, err := sql.Open("mysql", adminDSN)
	if err != nil {
		return nil, err
	}
	defer admin.Close()

	// 打开 slow log 到表：long_query_time=0 让每条语句都记录。
	setup := []string{
		"SET GLOBAL log_output = 'TABLE'",
		"SET GLOBAL slow_query_log = ON",
		"SET GLOBAL long_query_time = 0",
	}
	for _, s := range setup {
		if _, err := admin.ExecContext(ctx, s); err != nil {
			return nil, fmt.Errorf("perf: %s: %w", s, err)
		}
	}
	defer func() {
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), "SET GLOBAL slow_query_log = OFF")
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), "SET GLOBAL long_query_time = 10")
	}()

	traceDSN, err := withInterpolateParams(dsn)
	if err != nil {
		return nil, err
	}
	traceDB, err := mariadb.Open(traceDSN)
	if err != nil {
		return nil, err
	}
	defer traceDB.Close()
	runner := &Runner{DB: traceDB, Meta: meta, Ungrouped: ungrouped}

	// EXPLAIN 走原来的 DSN（二进制协议连接照样能执行 EXPLAIN）。
	plain, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	defer plain.Close()

	seen := map[string]bool{}
	out := []Trace{}
	for _, c := range Cases() {
		if c.Kind == KindResolveOnly {
			continue
		}
		if _, err := admin.ExecContext(ctx, "TRUNCATE TABLE mysql.slow_log"); err != nil {
			return nil, fmt.Errorf("perf: truncate slow_log: %w", err)
		}
		if err := runner.runOnce(ctx, c); err != nil {
			return nil, fmt.Errorf("perf: explain 采样用例 %s: %w", c.Name, err)
		}
		entries, err := readSlowLog(ctx, admin)
		if err != nil {
			return nil, err
		}
		// 只保留「最贵的三条」，且按 SQL 文本去重（分面五连发只留最慢那条之外的代表）。
		for _, e := range entries {
			key := normalizeSQL(e.SQL)
			if seen[key] {
				continue
			}
			seen[key] = true
			tr := Trace{
				Label:        fmt.Sprintf("%s｜%.1fms", c.Name, e.QueryTimeMS),
				SQL:          e.SQL,
				QueryTimeMS:  e.QueryTimeMS,
				RowsSent:     e.RowsSent,
				RowsExamined: e.RowsExamined,
			}
			tr.Explain = explainText(ctx, plain, "EXPLAIN "+e.SQL)
			tr.Analyze = explainText(ctx, plain, "ANALYZE FORMAT=JSON "+e.SQL)
			out = append(out, tr)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].QueryTimeMS > out[j].QueryTimeMS })
	return out, nil
}

type slowEntry struct {
	SQL          string
	QueryTimeMS  float64
	RowsSent     int64
	RowsExamined int64
}

// readSlowLog 读取当前 slow_log，按耗时降序取前 4 条。
func readSlowLog(ctx context.Context, admin *sql.DB) ([]slowEntry, error) {
	rows, err := admin.QueryContext(ctx,
		`SELECT sql_text, query_time, rows_sent, rows_examined
		 FROM mysql.slow_log ORDER BY query_time DESC LIMIT 4`)
	if err != nil {
		return nil, fmt.Errorf("perf: read slow_log: %w", err)
	}
	defer rows.Close()
	var out []slowEntry
	for rows.Next() {
		var (
			e  slowEntry
			qt string
		)
		if err := rows.Scan(&e.SQL, &qt, &e.RowsSent, &e.RowsExamined); err != nil {
			return nil, err
		}
		e.QueryTimeMS = parseQueryTime(qt)
		if strings.TrimSpace(e.SQL) == "" {
			continue
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// parseQueryTime 解析 slow_log 的 query_time。
//
// mysql.slow_log.query_time 的类型是 TIME(6)，走 TABLE 输出时驱动拿到的是
// "HH:MM:SS.ffffff" 形式的字符串（不是秒数），因此必须按时间格式解析；
// 早先按浮点解析会一律得到 0.0，报告里的「单条耗时」就是假的。
func parseQueryTime(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	// 纯秒数（例如 "0.001234"）也接受，便于用其它 log_output 模式时复用。
	if !strings.Contains(s, ":") {
		var sec float64
		if _, err := fmt.Sscanf(s, "%f", &sec); err == nil {
			return sec * 1000
		}
		return 0
	}
	var h, m int
	var sec float64
	if _, err := fmt.Sscanf(s, "%d:%d:%f", &h, &m, &sec); err != nil {
		return 0
	}
	return (float64(h)*3600 + float64(m)*60 + sec) * 1000
}

// explainText 执行 EXPLAIN/ANALYZE 并把结果拍平成文本（报告直接引用）。
func explainText(ctx context.Context, db *sql.DB, stmt string) string {
	rows, err := db.QueryContext(ctx, stmt)
	if err != nil {
		return "（无法执行：" + err.Error() + "）"
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return "（无法读取列：" + err.Error() + "）"
	}
	var b strings.Builder
	b.WriteString(strings.Join(cols, " | ") + "\n")
	b.WriteString(strings.Repeat("-", 60) + "\n")
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return b.String() + "（扫描失败：" + err.Error() + "）"
		}
		parts := make([]string, len(cols))
		for i := range vals {
			if vals[i].Valid {
				parts[i] = vals[i].String
			} else {
				parts[i] = "NULL"
			}
		}
		b.WriteString(strings.Join(parts, " | ") + "\n")
	}
	return b.String()
}

// normalizeSQL 把 SQL 折叠成「形状」用于去重（比较时忽略具体参数值）。
func normalizeSQL(s string) string {
	var b strings.Builder
	inQuote := rune(0)
	for _, r := range s {
		switch {
		case inQuote != 0:
			if r == inQuote {
				inQuote = 0
			}
		case r == '\'' || r == '"':
			inQuote = r
			b.WriteRune('?')
		case (r >= '0' && r <= '9'):
			// 数字折叠成一个占位，避免不同 LIMIT/ID 产生重复条目。
			b.WriteRune('0')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// withInterpolateParams 打开驱动的参数内联（只为 EXPLAIN 采样用）。
func withInterpolateParams(dsn string) (string, error) {
	if strings.Contains(dsn, "interpolateParams") {
		return dsn, nil
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&interpolateParams=true", nil
	}
	return dsn + "?interpolateParams=true", nil
}
