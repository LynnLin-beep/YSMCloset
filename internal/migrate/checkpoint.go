package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// checkpointVersion 是检查点文件格式版本；格式不兼容变更时递增，
// 旧文件会被明确拒绝而不是被误读成"进度为零"。
const checkpointVersion = 1

// Checkpoint 是正向迁移的进度文件（JSON），用于中断后续跑。
//
// 设计取舍：
//   - **粒度为表**：每张表在自己的事务里提交，提交成功后立刻落盘。中断最多重做
//     「正在写的那张表」，已提交的表不会重搬。
//   - **续跑靠幂等写入而不是行偏移**：源库在同一主键上的值可能已经变了（上游还在
//     写），按行号续会被挤错位；改成一整表重放 + `INSERT ... ON DUPLICATE KEY UPDATE`
//     全列覆盖，重复执行结果一致。
//   - **原子落盘**：写 `<file>.tmp` 再 rename，避免半个 JSON 被当成有效进度。
//   - **不写口令**：Target 只记录 `mariadb:用户@地址/库名`，不含密码。
type Checkpoint struct {
	// Version 是格式版本（见 checkpointVersion）。
	Version int `json:"version"`
	// Source 是源 SQLite 文件的绝对路径；续跑时必须一致。
	Source string `json:"source"`
	// Target 是目标库标识（脱敏，不含口令）；续跑时必须一致。
	Target string `json:"target"`
	// StartedAt 是首次开始时间（续跑不重置，便于运维判断跑了多久）。
	StartedAt time.Time `json:"started_at"`
	// UpdatedAt 是最近一次落盘时间。
	UpdatedAt time.Time `json:"updated_at"`
	// Completed 为 true 表示整次迁移（含词元回填与校验）已成功结束。
	Completed bool `json:"completed"`
	// Since 是增量条件（RFC3339Nano，可空）；续跑时必须一致。
	Since string `json:"since,omitempty"`
	// Tables 是逐表进度，键是 MariaDB 侧表名。
	Tables map[string]TableProgress `json:"tables"`

	path string
	// resumed 表示这份检查点是从磁盘读回来的（真正的"续跑"），而不是本次新建的。
	// 它决定是否跳过"目标库必须为空"的检查：只有续跑才允许目标非空。
	resumed bool
}

// TableProgress 是单表进度。
type TableProgress struct {
	// Committed 是已提交的行数（报告与审计用；续跑按整表重放，不按行偏移）。
	Committed int `json:"committed"`
	// Done 为 true 表示该表已整表提交，续跑时跳过。
	Done bool `json:"done"`
}

// LoadCheckpoint 读取检查点文件；文件不存在时返回 (nil, nil)（视为全新迁移）。
func LoadCheckpoint(path string) (*Checkpoint, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("migrate: 检查点路径为空")
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("migrate: 读取检查点 %s: %w", path, err)
	}
	var cp Checkpoint
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, fmt.Errorf("migrate: 检查点 %s 不是有效的 JSON（是否被手工改坏？）: %w", path, err)
	}
	if cp.Version != checkpointVersion {
		return nil, fmt.Errorf("migrate: 检查点 %s 的格式版本是 %d，当前支持 %d；请换一个新的 --checkpoint 文件",
			path, cp.Version, checkpointVersion)
	}
	cp.path = path
	if cp.Tables == nil {
		cp.Tables = map[string]TableProgress{}
	}
	return &cp, nil
}

// DoneTables 返回已整表提交的表名（按字母序，便于日志与测试断言）。
func (c *Checkpoint) DoneTables() []string {
	out := make([]string, 0, len(c.Tables))
	for name, p := range c.Tables {
		if p.Done {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Progress 返回单表进度；没有记录时返回零值与 false。
func (c *Checkpoint) Progress(table string) (TableProgress, bool) {
	p, ok := c.Tables[table]
	return p, ok
}

// markDone 记录一张表已提交完成。
func (c *Checkpoint) markDone(table string, rows int) {
	if c.Tables == nil {
		c.Tables = map[string]TableProgress{}
	}
	c.Tables[table] = TableProgress{Committed: rows, Done: true}
}

// save 原子落盘：同目录写临时文件 → fsync → rename。
func (c *Checkpoint) save() error {
	if c.path == "" {
		return fmt.Errorf("migrate: 检查点没有路径，无法保存")
	}
	c.UpdatedAt = time.Now().UTC()
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("migrate: 创建检查点目录 %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".ysmcloset-checkpoint-*.tmp")
	if err != nil {
		return fmt.Errorf("migrate: 写检查点临时文件: %w", err)
	}
	tmpName := tmp.Name()
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("migrate: 序列化检查点: %w", err)
	}
	// fsync 再 rename：断电后也不会留下"名字对、内容空"的进度文件。
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("migrate: 落盘检查点: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("migrate: 关闭检查点临时文件: %w", err)
	}
	if err := os.Rename(tmpName, c.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("migrate: 替换检查点 %s: %w", c.path, err)
	}
	return nil
}

// validateResume 校验检查点能否用于本次续跑：已完成、源库/目标库/增量条件变了都拒绝。
func (c *Checkpoint) validateResume(cfg Config, since *time.Time) error {
	if c.Completed {
		return fmt.Errorf("migrate: 检查点 %s 已完成（completed: true，上次结束于 %s）：拒绝重复迁移。"+
			"若要重新迁移，请换一个 --checkpoint 路径或删掉该文件；已有目标数据不会被自动清空",
			c.path, c.UpdatedAt.Format(time.RFC3339))
	}
	if src := absPath(cfg.SQLitePath); src != c.Source {
		return fmt.Errorf("migrate: 检查点 %s 对应的源库是 %s，与本次 --from %s 不一致；"+
			"续跑必须使用同一个源库（否则行数/主键对不上）", c.path, c.Source, src)
	}
	if target := dsnIdentity(cfg.TargetDSN); target != c.Target {
		return fmt.Errorf("migrate: 检查点 %s 对应的目标库是 %s，与本次 --db-dsn %s 不一致；"+
			"续跑必须写入同一个目标库", c.path, c.Target, target)
	}
	want := sinceString(since)
	if want != c.Since {
		return fmt.Errorf("migrate: 检查点 %s 记录的增量条件是 %q，与本次 --since %q 不一致；"+
			"改增量条件会让结果不可解释，请换一个新的 --checkpoint 文件", c.path, c.Since, want)
	}
	return nil
}

// newCheckpoint 构造全新检查点（尚未落盘）。
func newCheckpoint(cfg Config, since *time.Time) *Checkpoint {
	cp := &Checkpoint{
		Version:   checkpointVersion,
		Source:    absPath(cfg.SQLitePath),
		Target:    dsnIdentity(cfg.TargetDSN),
		StartedAt: time.Now().UTC(),
		Tables:    map[string]TableProgress{},
		path:      cfg.CheckpointPath,
	}
	cp.Since = sinceString(since)
	return cp
}

// prepareCheckpoint 读取/新建检查点；未启用检查点时返回 (nil, nil)。
//
// dryRun 为 true 时只读取进度、不做续跑校验：dry-run 是只读操作，
// 不该因为"检查点已完成"这种持久状态而失败。
func prepareCheckpoint(cfg Config, since *time.Time, dryRun bool) (*Checkpoint, error) {
	if strings.TrimSpace(cfg.CheckpointPath) == "" {
		return nil, nil
	}
	cp, err := LoadCheckpoint(cfg.CheckpointPath)
	if err != nil {
		return nil, err
	}
	if cp == nil {
		return newCheckpoint(cfg, since), nil
	}
	cp.resumed = true
	if dryRun {
		return cp, nil
	}
	if err := cp.validateResume(cfg, since); err != nil {
		return nil, err
	}
	return cp, nil
}

// sinceString 把增量条件规范化成检查点里保存的字符串。
func sinceString(since *time.Time) string {
	if since == nil {
		return ""
	}
	return since.UTC().Format(time.RFC3339Nano)
}

// absPath 归一源库路径（相对路径在不同工作目录下会被当成另一个库）。
func absPath(path string) string {
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// dsnIdentity 生成不含口令的目标库标识。
func dsnIdentity(dsn string) string {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		// 解析失败也要给出稳定标识，避免把整串（可能带口令）写进文件。
		return "mariadb:(无法解析的 DSN)"
	}
	return "mariadb:" + cfg.User + "@" + cfg.Addr + "/" + cfg.DBName
}
