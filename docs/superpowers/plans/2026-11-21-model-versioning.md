# 模型版本管理 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 把同一模型的 1.0/1.1/2.0 等版本归为一个组，列表每组只出现一次，可按版本预览与下载，并给每个版本记录备注。

**Architecture:** `models` 仍是一行一个版本（预览/revision/权限都不动）；新增 `model_groups` 与 `models.group_id/version_label/version_sort/notes/group_locked` 作为"展示与选择层"。收敛发生在检索适配器的可见集里（窗口函数，在可见性过滤之后），因此不会扩大可见范围。人工拆分/合并通过 `group_locked` 覆盖自动分组。原包下载是独立受控能力，默认关闭。

**Tech Stack:** Go 1.26（CGO 关闭）、MariaDB 10.11（默认后端）、SQLite（备选后端，必须与 MariaDB 语义等价）、React + Vite + Three.js、net/http、database/sql。

**Spec:** `docs/superpowers/specs/2026-11-21-model-versioning-design.md`（决策记录：`docs/adr/0003-model-versioning.md`）

## Global Constraints

- 环境：所有命令前先 `. scripts/env.sh`；数据库相关测试前 `. scripts/ci-local-mariadb.sh`。
- 不执行 `go mod tidy`；不新增第三方依赖。
- 契约文件 `internal/app/ports.go`、`internal/domain/**`、`api/openapi.yaml` 只能按本计划的签名修改（改签名=破坏契约）。
- 两个适配器语义必须逐条等价；`tests/parity` 必须继续通过并覆盖新字段。
- 错误必须以 `domain` 里的哨兵值返回：`ErrNotFound`、`ErrForbidden`、`ErrPreconditionFailed`、`ErrValidation`、`ErrUnsupported`。
- 迁移只允许"建表/加列/加索引"，且 MariaDB 的加列必须写 `IF NOT EXISTS`；不做数据迁移（数据回填走 Go，幂等）。
- 权限：组操作与备注编辑需要编辑者及以上；下载遵循该版本的可见性。
- 版本词元识别必须是纯函数（`internal/modelversion`），不得依赖数据库或文件系统。
- 提交粒度：每个 Task 结束提交一次；提交信息用中文，说明"为什么"而不只是"改了什么"。

---

### Task 1: 版本识别纯逻辑包

**Files:**
- Create: `internal/modelversion/modelversion.go`
- Test: `internal/modelversion/modelversion_test.go`

**Interfaces:**
- Produces:
  - `type Policy struct { MaxLabelLen int }`；`func DefaultPolicy() Policy`（`MaxLabelLen=16`）
  - `type Parsed struct { Title string; GroupKey string; VersionLabel string; VersionSort int64; HasVersion bool }`
  - `func Parse(p Policy, base string) Parsed` —— `base` 是文件名（可带扩展名）或目录名
  - `func SortKey(parts []int) int64`
  - `func NormalizeTitle(s string) string`（= `textnorm.Normalize` + 连续分隔符折叠为单个 `_`）

- [ ] **Step 1: 写失败测试**

```go
package modelversion

import "testing"

func TestParseRecognizesExplicitVersions(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		base    string
		title   string
		label   string
		sortKey int64
		has     bool
	}{
		{"初音_未来_1.0.ysm", "初音_未来", "1.0", 1_000_000_000_000, true},
		{"初音_未来_1.10.ysm", "初音_未来", "1.10", 1_000_010_000_000, true},
		{"初音_未来_1.9.zip", "初音_未来", "1.9", 1_000_009_000_000, true},
		{"Miku_v2", "Miku", "v2", 2_000_000_000_000, true},
		{"Miku_VER3.1.4", "Miku", "VER3.1.4", 3_000_001_000_004, true},
		{"模型 2.10", "模型", "2.10", 2_000_010_000_000, true},
		{"初音_未来 002", "初音_未来 002", "", 0, false},
		{"初音未来", "初音未来", "", 0, false},
		{"1.0.ysm", "1.0", "", 0, false}, // 整名即版本 → 不分组（ledger 冲突①）
	}
	for _, c := range cases {
		got := Parse(p, c.base)
		if got.Title != c.title || got.VersionLabel != c.label || got.VersionSort != c.sortKey || got.HasVersion != c.has {
			t.Fatalf("Parse(%q) = %+v, want title=%q label=%q sort=%d has=%v", c.base, got, c.title, c.label, c.sortKey, c.has)
		}
	}
}

func TestParseNormalizesGroupKey(t *testing.T) {
	p := DefaultPolicy()
	a := Parse(p, "初音 未来_1.0.ysm")
	b := Parse(p, "初音_未来 1.0.ysm")
	if a.GroupKey != b.GroupKey {
		t.Fatalf("group keys differ: %q vs %q", a.GroupKey, b.GroupKey)
	}
	if a.GroupKey == "" {
		t.Fatal("group key must not be empty")
	}
}

func TestSortKeyOrdersNumerically(t *testing.T) {
	if SortKey([]int{1, 10}) <= SortKey([]int{1, 9}) {
		t.Fatal("1.10 must sort after 1.9")
	}
	if SortKey(nil) != 0 {
		t.Fatal("no version must be 0")
	}
}

func TestParseRejectsTrailingJunk(t *testing.T) {
	p := DefaultPolicy()
	if got := Parse(p, "模型_1.0_beta"); got.HasVersion {
		t.Fatalf("1.0_beta must not be a version: %+v", got)
	}
	if got := Parse(p, "模型_default"); got.HasVersion {
		t.Fatalf("default must not be a version: %+v", got)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `. scripts/env.sh && go test ./internal/modelversion/ -count=1`
Expected: 编译失败 `undefined: Parse` / `undefined: DefaultPolicy`

- [ ] **Step 3: 写最小实现**

```go
// Package modelversion 识别"同一模型的不同版本"，例如 初音_未来_1.0.ysm 与 初音_未来_2.0.ysm。
//
// 只认显式版本词元（v1.2 / 1.0 / 1.2.3）；纯整数（002、3）不算版本——
// 真实素材里它们多是编号，识别会把不相干的模型并成一组（ADR 0003 §1）。
package modelversion

import (
	"strconv"
	"strings"

	"github.com/ysm-model-manager/ymm/internal/textnorm"
)

// Policy 是识别策略。零值请用 DefaultPolicy()。
type Policy struct{ MaxLabelLen int }

// DefaultPolicy 返回默认策略。
func DefaultPolicy() Policy { return Policy{MaxLabelLen: 16} }

// Parsed 是识别结果。
type Parsed struct {
	Title        string
	GroupKey     string
	VersionLabel string
	VersionSort  int64
	HasVersion   bool
}

// Parse 解析文件名或目录名。
func Parse(p Policy, base string) Parsed {
	if p.MaxLabelLen <= 0 {
		p = DefaultPolicy()
	}
	name := stripExt(base)
	sep, idx := trailingSeparator(name)
	if idx < 0 {
		return Parsed{Title: name, GroupKey: NormalizeTitle(name)}
	}
	token := name[idx+1:]
	label, parts, ok := parseVersionToken(p, token)
	if !ok {
		return Parsed{Title: name, GroupKey: NormalizeTitle(name)}
	}
	title := strings.TrimRight(name[:idx], sep)
	return Parsed{
		Title:        title,
		GroupKey:     NormalizeTitle(title),
		VersionLabel: label,
		VersionSort:  SortKey(parts),
		HasVersion:   true,
	}
}

// SortKey 把版本段映射成可比较的数值键（1.10 > 1.9）。
	// 段宽 1e6：解析允许每段 6 位十进制，1.1000 与 2.0 若用 1e3 段宽会撞键。
	// 最大键 999999*1e12 + 999999*1e6 + 999999 ≈ 1e18，int64（9.22e18）约 9 倍余量；
	// 同时这也是 version_sort BIGINT 的余量，放宽段位数或加第 4 段会同时顶爆两处。
	weights := [...]int64{1_000_000_000_000, 1_000_000, 1}
	var key int64
	for i := 0; i < len(weights) && i < len(parts); i++ {
		key += int64(parts[i]) * weights[i]
	}
	return key
}

// NormalizeTitle 归一标题（大小写/全半角/空白折叠），连续分隔符折叠为单个 "_"。
func NormalizeTitle(s string) string {
	normalized := textnorm.Normalize(strings.TrimSpace(s))
	return collapseSeparators(normalized)
}

func collapseSeparators(s string) string {
	var b strings.Builder
	prevSep := false
	for _, r := range s {
		isSep := r == '_' || r == '-' || r == ' ' || r == '\t'
		if isSep {
			if !prevSep {
				b.WriteRune('_')
			}
			prevSep = true
			continue
		}
		prevSep = false
		b.WriteRune(r)
	}
	return strings.Trim(b.String(), "_")
}

// knownExts 是允许剥离的扩展名；不用"最后一个点"的启发式（版本号本身含点）。
var knownExts = []string{".bbmodel", ".gltf", ".jpeg", ".webp", ".json", ".ysm",
	".zip", ".7z", ".png", ".jpg", ".gif", ".txt", ".md", ".glb"}

func stripExt(base string) string {
	for _, ext := range knownExts {
		if len(base) > len(ext) && strings.EqualFold(base[len(base)-len(ext):], ext) {
			return base[:len(base)-len(ext)]
		}
	}
	return base
}

func trailingSeparator(name string) (byte, int) {
	for i := len(name) - 1; i >= 0; i-- {
		switch name[i] {
		case '_', '-', ' ':
			return name[i], i
		}
	}
	return 0, -1
}

func parseVersionToken(p Policy, token string) (string, []int, bool) {
	trimmed := strings.TrimSpace(token)
	lower := strings.ToLower(trimmed)
	rest := trimmed
	switch {
	case strings.HasPrefix(lower, "version"):
		rest = trimmed[len("version"):]
	case strings.HasPrefix(lower, "ver"):
		rest = trimmed[len("ver"):]
	case strings.HasPrefix(lower, "v"):
		rest = trimmed[1:]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || len(trimmed) > p.MaxLabelLen {
		return "", nil, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) > 3 {
		return "", nil, false
	}
	explicit := rest != trimmed // 有 v/ver/version 前缀
	nums := make([]int, 0, len(parts))
	for _, part := range parts {
		if part == "" || len(part) > 6 {
			return "", nil, false
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return "", nil, false
		}
		nums = append(nums, n)
	}
	// 纯整数（无点、无前缀）不算版本。
	if !explicit && len(nums) == 1 {
		return "", nil, false
	}
	return trimmed, nums, true
}
```

- [ ] **Step 4: 运行，确认通过**

Run: `. scripts/env.sh && go test ./internal/modelversion/ -count=1 -v`
Expected: 全部 PASS（4 个 Test 函数）

- [ ] **Step 5: 提交**

```bash
git add internal/modelversion
git commit -m "feat(modelversion): 版本词元识别与排序键（纯逻辑）"
```

---

### Task 2: 领域类型与持久层端口（契约）

**Files:**
- Modify: `internal/domain/model.go`（新增结构体与字段）
- Modify: `internal/app/ports.go`（`ModelRepo` 与新增 `GroupRepo`）
- Modify: `internal/app/app.go`（`Deps.Groups`、`Config.AllowPackageDownload` 等）
- Test: `internal/app/ports_compile_test.go`（用编译期断言锁签名）

**Interfaces:**
- Produces:
  - `domain.ModelSummary` 增字段：`GroupKey string`、`GroupTitle string`、`VersionLabel string`、`VersionSort int64`、`VersionCount int`、`Notes string`
  - `domain.ModelDetail` 增字段：`Group *domain.ModelGroup`、`Versions []domain.ModelVersion`
  - `type domain.ModelVersion struct { ModelID; VersionLabel string; VersionSort int64; State ModelState; Capability Capability; PreviewUnavailableReason string; Notes string; IsCurrent bool }`
  - `type domain.ModelGroup struct { ID GroupID; GroupKey string; Title string; Manual bool; MemberCount int; CreatedAt time.Time }`
  - `type domain.GroupID string`
  - `domain.MetadataPatch` 增 `Notes *string`
  - `app.ModelRepo` 增：`AssignGroup(ctx, modelID domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error`、`Versions(ctx, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error)`
  - `app.GroupRepo`：`Ensure/Get/List/Rename/AssignMembers/Members`
  - `app.Deps` 增 `Groups GroupRepo`；`app.Config` 增 `AllowPackageDownload bool`、`PackageMaxBytes int64`

- [ ] **Step 1: 写失败测试（编译期契约）**

```go
package app_test

import (
	"context"
	"time"

	"github.com/ysm-model-manager/ymm/internal/app"
	"github.com/ysm-model-manager/ymm/internal/domain"
)

// 用编译期断言锁住端口签名：改了签名这里就编译失败。
var _ = func(ctx context.Context, r app.ModelRepo, vis domain.VisibilityFilter) {
	_ = r.AssignGroup(ctx, "m", "k", "t", "1.0", 1_000_000, time.Now())
	_, _ = r.Versions(ctx, vis, "m")
}

var _ = func(ctx context.Context, g app.GroupRepo) {
	_, _ = g.Ensure(ctx, "k", "title", time.Now())
	_, _ = g.Get(ctx, "g")
	_, _ = g.List(ctx)
	_ = g.Rename(ctx, "g", "new", time.Now())
	_ = g.AssignMembers(ctx, "g", []domain.ModelID{"m"}, true, time.Now())
	_, _ = g.Members(ctx, "g")
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `. scripts/env.sh && go test ./internal/app/ -run TestNothing -count=1`
Expected: 编译失败（`g.Ensure undefined` 等）

- [ ] **Step 3: 定义类型与端口**

在 `internal/domain/model.go` 里给 `ModelSummary`/`ModelDetail` 加字段，并新增：

```go
// GroupID 是模型组标识。
type GroupID string

// ModelGroup 是"同一模型的多个版本"的聚合标识（ADR 0003）。
type ModelGroup struct {
	ID          GroupID   `json:"id"`
	GroupKey    string    `json:"groupKey"`
	Title       string    `json:"title"`
	Manual      bool      `json:"manual"`
	MemberCount int       `json:"memberCount"`
	CreatedAt   time.Time `json:"createdAt"`
}

// ModelVersion 是组内一个可独立预览/下载的版本（即一条 models 记录）。
type ModelVersion struct {
	ModelID                  ModelID    `json:"modelId"`
	VersionLabel             string     `json:"versionLabel"`
	VersionSort              int64      `json:"versionSort"`
	State                    ModelState `json:"state"`
	Capability               Capability `json:"capability"`
	PreviewUnavailableReason string     `json:"previewUnavailableReason,omitempty"`
	Notes                    string     `json:"notes,omitempty"`
	IsCurrent                bool       `json:"isCurrent"`
}
```

`internal/app/ports.go`：

```go
// GroupRepo 是模型组（同模型多版本）的存储端口。
type GroupRepo interface {
	// Ensure 按 group_key 取或建，返回持久化后的组。
	Ensure(ctx context.Context, groupKey, title string, now time.Time) (*domain.ModelGroup, error)
	Get(ctx context.Context, id domain.GroupID) (*domain.ModelGroup, error)
	List(ctx context.Context) ([]domain.ModelGroup, error)
	Rename(ctx context.Context, id domain.GroupID, title string, now time.Time) error
	// AssignMembers 把模型移入组（groupID 为空表示移出到"独立"），并设置 group_locked。
	AssignMembers(ctx context.Context, groupID domain.GroupID, modelIDs []domain.ModelID, locked bool, now time.Time) error
	Members(ctx context.Context, id domain.GroupID) ([]domain.ModelSummary, error)
}
```

`ModelRepo` 追加：

```go
	// AssignGroup 计算并写入组归属（ingest 调用；group_locked 的模型只更新版本号）。
	AssignGroup(ctx context.Context, modelID domain.ModelID, groupKey, title, versionLabel string, versionSort int64, now time.Time) error
	// Versions 返回同组内当前主体可见的版本（按 version_sort 降序）。
	Versions(ctx context.Context, vis domain.VisibilityFilter, modelID domain.ModelID) ([]domain.ModelVersion, error)
```

`MetadataPatch` 增 `Notes *string`。`app.Deps` 增 `Groups GroupRepo`；`app.Config` 增 `AllowPackageDownload bool`、`PackageMaxBytes int64`。
- 新增哨兵：`ErrConflict`（→409）与 `ErrPayloadTooLarge`（→413）。两者都加到 `internal/domain/errors.go`，
  并在 `internal/httpapi/errors.go` 的 `classify` 里映射（`ErrConflict` → 409 `CONFLICT`；
  `ErrPayloadTooLarge` → 413 `PAYLOAD_TOO_LARGE`，与既有 `errPayloadTooLarge` 同一状态码）。

- [ ] **Step 4: 运行编译**

Run: `. scripts/env.sh && go build ./internal/domain/ ./internal/app/`
Expected: 通过（此时适配器还没实现，`go build ./...` 会失败——这是预期的，Task 3/4 修）

- [ ] **Step 5: 提交**

```bash
git add internal/domain internal/app
git commit -m "feat(contract): 版本组/版本/备注的类型与端口"
```

---

### Task 3: 迁移与 MariaDB 适配器

**Files:**
- Create: `internal/persistence/mariadb/migrations/0004_model_groups.sql`
- Modify: `internal/persistence/mariadb/models.go`（列清单、扫描、AssignGroup、Versions、notes）
- Modify: `internal/persistence/mariadb/search.go`（收敛 + version_count）
- Create: `internal/persistence/mariadb/groups.go`
- Test: `internal/persistence/mariadb/groups_test.go`

**Interfaces:**
- Consumes: Task 1 `modelversion.Parse`；Task 2 端口签名
- Produces: `*DB` 的 `Groups()` 仓储（`app.GroupRepo` 实现）；`ModelRepo.AssignGroup/Versions` 的 MariaDB 实现

- [ ] **Step 1: 写迁移**

```sql
-- 0004_model_groups.sql — 模型版本组（ADR 0003）
--
-- 组只是"展示与选择层"：标签与可见性仍在 models 上，组永不扩大可见范围。
CREATE TABLE IF NOT EXISTS model_groups (
  id          VARCHAR(40)  NOT NULL PRIMARY KEY,
  group_key   VARCHAR(255) NOT NULL,
  group_key_hash CHAR(64) AS (SHA2(group_key, 256)) PERSISTENT NOT NULL,
  title       VARCHAR(255) NOT NULL,
  manual      TINYINT(1)   NOT NULL DEFAULT 0,
  created_at  DATETIME(3)  NOT NULL,
  UNIQUE KEY uk_model_groups_key (group_key_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE models
  ADD COLUMN IF NOT EXISTS group_id      VARCHAR(40)  NULL,
  ADD COLUMN IF NOT EXISTS version_label VARCHAR(32)  NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS version_sort  BIGINT       NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS notes         VARCHAR(1000) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS group_locked  TINYINT(1)   NOT NULL DEFAULT 0;

ALTER TABLE models
  ADD KEY IF NOT EXISTS idx_models_group_version (group_id, version_sort);

ALTER TABLE roots
  ADD COLUMN IF NOT EXISTS download_enabled TINYINT(1) NOT NULL DEFAULT 1;
```

- [ ] **Step 2: 写失败测试（收敛 + 组操作）**

```go
func TestSearchCollapsesVersionsOfSameGroup(t *testing.T) {
	// 建同组三个版本（1.0 / 1.9 / 1.10），全部 published；断言：
	//  1) SearchVisible 只返回 1 行；
	//  2) 该行 versionLabel == "1.10"（数值排序，不是字符串）；
	//  3) VersionCount == 3；
	//  4) Facets 里每个标签计数按"组"计（=1）而不是按版本（=3）。
}
```

（具体 seed 复用 `fixtures_test.go` 的建库 helper；断言用 `domain.SearchResult` 的 `Items`/`Facets`。）

- [ ] **Step 3: 运行，确认失败**

Run: `. scripts/env.sh && . scripts/ci-local-mariadb.sh && go test ./internal/persistence/mariadb/ -run TestSearchCollapsesVersionsOfSameGroup -count=1`
Expected: FAIL（返回 3 行 / 无 versionCount 字段）

- [ ] **Step 4: 实现**

要点（照抄语义，不要自由发挥）：

1. `models.go` 的 `modelColumns` 增 `group_id, version_label, version_sort, notes, group_locked`；扫描函数同步。
2. `AssignGroup`：`group_key` 为空 → 直接返回（不分组）；否则在一个事务外调用 `Groups().Ensure` 拿组，再
   `UPDATE models SET group_id=?, version_label=?, version_sort=? WHERE id=? AND group_locked=0`
   （`group_locked=1` 时只更新版本号，不改 `group_id`）。
3. `search.go` 的可见集派生表追加：

```sql
ROW_NUMBER() OVER (
  PARTITION BY COALESCE(m.group_id, CONCAT('model:', m.id))
  ORDER BY m.version_sort DESC, m.updated_at DESC, m.id ASC
) AS rn,
COUNT(*) OVER (PARTITION BY COALESCE(m.group_id, CONCAT('model:', m.id))) AS version_count
```

外层 `WHERE rn = 1`，并把 `version_count` 选进 `ModelSummary.VersionCount`；`groupKey/groupTitle`
用 `LEFT JOIN model_groups g ON g.id = m.group_id` 取（无组时 `groupKey = CONCAT('model:', m.id)`、`groupTitle = m.display_name`）。

4. `groups.go` 实现 `app.GroupRepo`：`Ensure` 用 `INSERT ... ON DUPLICATE KEY UPDATE id=id` 后按 `group_key_hash` 读回；
   `AssignMembers` 逐条 `UPDATE models SET group_id=?, group_locked=?`；`Members` 复用 `ModelSummary` 查询。
5. `PatchMetadata` 支持 `Notes *string`（空串表示清空），并在 `modelColumns` 变更后检查所有 `SELECT` 列表。

- [ ] **Step 5: 运行，确认通过**

Run: `. scripts/env.sh && . scripts/ci-local-mariadb.sh && go test ./internal/persistence/mariadb/ -count=1`
Expected: 全绿（包含原有 101 个用例）

- [ ] **Step 6: 提交**

```bash
git add internal/persistence/mariadb
git commit -m "feat(store): MariaDB 版本组、收敛检索与备注字段"
```

---

### Task 4: SQLite 适配器与双后端等价

**Files:**
- Create: `internal/persistence/sqlite/migrations/0006_model_groups.sql`
- Modify: `internal/persistence/sqlite/{models,search,roots}.go`
- Create: `internal/persistence/sqlite/groups.go`
- Modify: `tests/parity/parity_test.go`（快照增 `groupKey/versionLabel/versionCount/notes`）

**Interfaces:**
- Consumes: Task 2 端口；Task 3 的语义（SQL 方言不同，语义必须一致）
- Produces: SQLite 版的 `Groups()` 与收敛检索

- [ ] **Step 1: 写迁移与失败测试**（同一组三版本 → 1 行、`1.10 > 1.9`、`versionCount=3`）
- [ ] **Step 2: 运行确认失败**
- [ ] **Step 3: 实现**（SQLite ≥3.25 支持窗口函数；`group_key` 直接 `UNIQUE`，不需要哈希列；`COALESCE(group_id, 'model:'||id)`）
- [ ] **Step 4: parity 快照加字段并跑通**

Run: `. scripts/env.sh && . scripts/ci-local-mariadb.sh && go test ./tests/parity/ -count=1 -v`
Expected: `TestBackendsBehaveIdentically` PASS，且快照里出现 `groupKey/versionLabel/versionCount/notes`
- [ ] **Step 5: 提交**

---

### Task 5: ingest 自动分组与历史回填

**Files:**
- Modify: `internal/ingest/ingest.go`（创建模型后计算并写入组归属、预填备注）
- Create: `internal/ingest/backfill.go`
- Modify: `internal/wire/wire.go`（启动时触发一次回填，带日志）
- Test: `internal/ingest/backfill_test.go`

**Interfaces:**
- Consumes: `modelversion.Parse`、`ModelRepo.AssignGroup`、`GroupRepo.Ensure`
- Produces: `func (w *Worker) BackfillGroups(ctx context.Context, batch int) (int, error)`；启动时调用（`batch=500`）

- [ ] **Step 1: 写失败测试**：三个历史模型（`group_id IS NULL`）→ 回填后同组、版本号正确、`group_locked=1` 的不被改动、重复回填不产生新组
- [ ] **Step 2: 运行确认失败**
- [ ] **Step 3: 实现**：ingest 成功创建模型后调用 `AssignGroup`；`BackfillGroups` 分批扫 `group_id IS NULL AND group_locked = 0`，逐条 `AssignGroup`，返回处理条数
- [ ] **Step 4: 运行确认通过**，并验证幂等（连跑两次第二次返回 0）
- [ ] **Step 5: 提交**

---

### Task 6: 应用层用例（版本列表、备注、组管理）

**Files:**
- Create: `internal/app/versions.go`
- Create: `internal/app/groups.go`
- Modify: `internal/app/library.go`（`PatchModel` 支持 `notes`；详情填充版本）
- Modify: `internal/app/service.go`（接口新增方法）
- Test: `internal/app/versions_test.go`、`internal/app/groups_test.go`

**Interfaces:**
- Produces:
  - `func (a *App) Versions(ctx, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error)`
  - `func (a *App) MergeGroup(ctx, p, groupID domain.GroupID, modelIDs []domain.ModelID) error`（编辑者+，403/404 语义）
  - `func (a *App) SplitGroup(ctx, p, groupID domain.GroupID, modelIDs []domain.ModelID) error`（拆出到新组）
  - `func (a *App) RenameGroup(ctx, p, groupID domain.GroupID, title string) error`
  - `func (a *App) ListGroups(ctx, p) ([]domain.ModelGroup, error)`
  - `PatchRequest` 增 `Notes *string`；`PatchModel` 把它传给 `MetadataPatch.Notes` 并写审计 `model.notes_update`
- 版本列表要求：不可见版本**不出现**；`IsCurrent` = 该版本即请求的 modelID；按 `VersionSort DESC, UpdatedAt DESC` 排序
- 并入校验：同一组已存在相同 `version_label` → `domain.ErrConflict`（→ 409 `DUPLICATE_VERSION`）

- [ ] **Step 1–5:** 按 TDD 写测试（含 ACL 负例：不可见版本不出现在 `Versions`；组操作对普通用户 403）→ 实现 → 跑 `go test ./internal/app/` → 提交

---

### Task 7: HTTP 路由与 OpenAPI

**Files:**
- Create: `internal/httpapi/groups.go`、`internal/httpapi/versions.go`
- Modify: `internal/httpapi/router.go`、`internal/httpapi/models.go`（`notes` 字段）
- Modify: `api/openapi.yaml`
- Test: `internal/httpapi/routes_test.go`（数量对齐）、`internal/httpapi/fake_test.go`（补方法）

**Interfaces:**
- Produces 路由：
  - `GET /api/v1/models/{id}/versions`
  - `GET /api/v1/admin/model-groups`、`PATCH /api/v1/admin/model-groups/{id}`
  - `POST /api/v1/admin/model-groups/{id}/members`、`POST /api/v1/admin/model-groups/{id}/split`
  - `GET /api/v1/models?grouped=false`（透传到 `SearchSpec.Grouped`）
- 错误码：`DUPLICATE_VERSION` → 409；组不存在 → 404

- [ ] **Step 1–5:** TDD：先加路由测试（期望 43 个操作：现有 38 + 6）→ 实现 handler → 更新 OpenAPI → 跑 `go test ./internal/httpapi/` → 提交

---

### Task 8: 受控原包下载

**Files:**
- Create: `internal/app/download.go`、`internal/httpapi/download.go`
- Modify: `internal/wire/wire.go`（`Config.AllowPackageDownload`、`PackageMaxBytes`）
- Test: `tests/acceptance/m5_download_test.go`

**Interfaces:**
- Produces: `func (a *App) OpenPackage(ctx, p domain.Principal, modelID domain.ModelID) (*domain.PackageStream, error)`
  - `domain.PackageStream{ Reader io.ReadCloser; Name string; Size int64 }`
- 守卫顺序：可见+published → 来源 active → 全局开关 → 根 `download_enabled` → 路径守卫 → 大小上限
- 失败码：`DOWNLOAD_DISABLED` 403、`SOURCE_UNAVAILABLE` 409、`PAYLOAD_TOO_LARGE` 413、不可见 404
- 目录打包：写 `<data-dir>/tmp/pkg-<rand>.zip`，返回后由 handler `defer os.Remove`
- 审计：`model.package_download`（`version=<label> bytes=<n>`）

- [ ] **Step 1–6:** TDD：验收测试先写"默认关闭 → 403"与"开启后 200 + 字节一致 + 审计存在" → 实现 → 跑 `go test ./tests/acceptance/ -run TestPackageDownload` → 提交

---

### Task 9: 前端（版本选择、备注、组徽标）

**Files:**
- Modify: `web/src/features/detail/ModelDetail.tsx`（版本下拉、备注编辑、下载按钮）
- Modify: `web/src/features/search/ModelCard.tsx`（"共 N 个版本"徽标 + 备注摘要）
- Modify: `web/src/api/types.ts`（按 OpenAPI 重新生成或手工补类型）
- Test: `web/src/features/detail/versions.test.ts`（纯逻辑：排序/当前项/禁用态）

- [ ] **Step 1–5:** 先写纯逻辑测试（版本排序、默认选中当前、下载禁用条件）→ 实现组件 → `pnpm -C web test && pnpm -C web build` → 提交

---

### Task 10: 端到端验收

**Files:**
- Create: `tests/acceptance/m5_versioning_test.go`

**验收断言（缺一不可）：**
1. 三个版本（1.0/1.9/1.10）扫描后：`/models` 只返回 1 条，`versionLabel=1.10`、`versionCount=3`
2. `/models/{id}/versions` 返回 3 条，降序 `1.10,1.9,1.0`，`isCurrent` 命中请求的版本
3. 给其中 1.0 挂受限标签（只允许另一组）→ 列表 `versionCount=2`，版本列表 2 条，1.0 不出现
4. `PATCH /models/{id}` 写 `notes` → 详情与列表可见；超长 → 422
5. 人工拆分：`POST /admin/model-groups/{id}/split` → 出现两个组，列表两条；再 `merge` 回来 → 一条
6. 下载开关关闭 → 403；打开 → 200 且内容与源文件一致，审计有 `model.package_download`
7. 重扫后 `group_locked=1` 的组不被自动分组改回

- [ ] **Step 1–4:** 写测试 → 跑失败 → 实现缺口 → 跑通 → 提交

---

### Task 11: 文档、CI 与性能复核

**Files:**
- Modify: `docs/operations/runbook.md`（版本组、下载开关、回填命令）
- Modify: `docs/operations/release-notes.md`（语义变化：列表条数；下载开关；回填）
- Modify: `README.md`（CLI 表加 `ymm groups`、`ymm backfill-groups`）
- Create: `cmd/ymm/groups.go`（`groups list|merge|split|rename`）+ `cmd/ymm/backfill.go`

- [ ] **Step 1:** 写 CLI 并冒烟（`ymm groups list` 在演示库上输出分组）
- [ ] **Step 2:** 更新三份文档
- [ ] **Step 3:** 性能复核：用 `scripts/perf-baseline.sh --quick` 对照，确认收敛未使列表/分面 p95 劣化超过 20%
- [ ] **Step 4:** `scripts/ci.sh` 全绿
- [ ] **Step 5:** 提交

---

## 自查（写完后执行）

- **规格覆盖**：§2 识别 → Task 1；§3 数据模型 → Task 2/3/4；§4 收敛 → Task 3/4；§5 API → Task 6/7；§6 下载 → Task 8；§7 备注 → Task 5/6/7；§8 前端 → Task 9；§9 一致性 → Task 5/6；§11 测试 → Task 3/4/10；§12 兼容 → Task 11。
- **占位符**：无 TBD；每个 Task 都给了可执行命令与断言。
- **类型一致**：`ModelVersion/ModelGroup/GroupID`、`AssignGroup/Versions/Ensure/AssignMembers` 在 Task 2 定义，Task 3/4/6 使用同名。

---

## 补充：Task 6–10 的具体断言与签名（实施者直接照抄）

### Task 6 细节

`internal/app/versions.go`：

```go
// Versions 返回同组内当前主体可见的版本（按版本号降序）。
//
// 不可见版本不出现——与详情一致：不可见 = 不存在。
func (a *App) Versions(ctx context.Context, p domain.Principal, modelID domain.ModelID) ([]domain.ModelVersion, error) {
	var out []domain.ModelVersion
	err := a.store.WithTx(ctx, func(ctx context.Context, tx Tx) error {
		vis, err := a.authorizer.Resolve(ctx, tx, p)
		if err != nil {
			return err
		}
		// 先确认目标模型对该主体可见，否则 404（不泄露存在性）。
		if _, err := tx.Models().Detail(ctx, vis, modelID); err != nil {
			return err
		}
		versions, err := tx.Models().Versions(ctx, vis, modelID)
		if err != nil {
			return err
		}
		out = versions
		return nil
	})
	return out, err
}
```

`internal/app/groups.go`（并入/拆出/改名/列表）：

```go
// MergeGroup 把模型并入目标组（编辑者及以上）。同组出现相同版本号 → domain.ErrConflict。
func (a *App) MergeGroup(ctx context.Context, p domain.Principal, groupID domain.GroupID, modelIDs []domain.ModelID) error
// SplitGroup 把模型从组里拆到一个新组（标题 = 组标题 + "_split"），并置 group_locked。
func (a *App) SplitGroup(ctx context.Context, p domain.Principal, groupID domain.GroupID, modelIDs []domain.ModelID) error
// RenameGroup 改组标题（manual=true）。
func (a *App) RenameGroup(ctx context.Context, p domain.Principal, groupID domain.GroupID, title string) error
// ListGroups 返回全部组（仅管理员）。
func (a *App) ListGroups(ctx context.Context, p domain.Principal) ([]domain.ModelGroup, error)
```

权限：非管理员/编辑者 → `domain.ErrForbidden`；组不存在或对主体全不可见 → `domain.ErrNotFound`。
审计：`group.merge` / `group.split` / `group.rename`，detail 写 `group=<id> models=<n>`。

`PatchRequest` 增 `Notes *string`；`PatchModel` 在 `validating` 阶段校验 `len([]rune(*Notes)) <= 1000`，
超出 → `domain.NewValidation(domain.FieldError{Field: "notes", Reason: "too long"})`；
写入 `MetadataPatch.Notes`，成功后写审计 `model.notes_update`。

测试（`internal/app/versions_test.go`）：

```go
func TestVersionsHidesInvisibleVersions(t *testing.T) {
	// 组内 3 个版本，其中 v1.0 挂"只允许另一组"的受限标签。
	// 断言：Versions 返回 2 条；不含 v1.0；顺序 1.10 > 1.9；IsCurrent 只对传入 modelID 为 true。
}

func TestPatchNotesValidatesLength(t *testing.T) {
	// 1001 个字符 → domain.ValidationError，Field == "notes"
	// 1000 个字符 → 成功，且 audit 里有 model.notes_update
}
```

### Task 7 细节

```go
// internal/httpapi/versions.go
func (s *server) modelVersions(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	versions, err := s.svc.Versions(r.Context(), *p, domain.ModelID(r.PathValue("id")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": versions})
}
```

路由注册（`router.go` 的 routes 表，顺序与 OpenAPI 保持一致）：

```go
{method: http.MethodGet, path: "/models/{id}/versions", bind: func(s *server) http.HandlerFunc { return s.modelVersions }},
{method: http.MethodGet, path: "/admin/model-groups", bind: func(s *server) http.HandlerFunc { return s.listGroups }},
{method: http.MethodPatch, path: "/admin/model-groups/{id}", bind: func(s *server) http.HandlerFunc { return s.renameGroup }},
{method: http.MethodPost, path: "/admin/model-groups/{id}/members", bind: func(s *server) http.HandlerFunc { return s.mergeGroup }},
{method: http.MethodPost, path: "/admin/model-groups/{id}/split", bind: func(s *server) http.HandlerFunc { return s.splitGroup }},
```

`classify()` 增：`case errors.Is(err, domain.ErrConflict): return http.StatusConflict, "CONFLICT", "conflict"`。
`domain.ErrConflict` 在 `internal/domain/errors.go` 新增（Task 2 里定义）。

OpenAPI：新增/修改 5 个路径 + `ModelVersion`/`ModelGroup`/`Notes` schema；
`routes_test.go` 的数量断言从 38 改成 43（Task 8 再加 `/models/{id}/package` → 44）。

`GET /models` 增查询参数 `grouped`（默认 true）：`false` 时 `SearchSpec.Grouped=false`，
适配器跳过收敛（`rn` 条件不加），用于脚本与旧前端。

### Task 8 细节

```go
// domain.PackageStream 是待发送的源包（单文件或临时 zip）。
type PackageStream struct {
	Reader io.ReadCloser
	Name   string
	Size   int64
}
```

守卫顺序与错误（每一条都要有测试）：

| 守卫 | 条件 | 错误 |
|---|---|---|
| 可见性 | `Detail(vis, modelID)` 失败 | `ErrNotFound` |
| 发布状态 | `model.State != published` | `ErrConflict`（409 `SOURCE_UNAVAILABLE`） |
| 来源状态 | `source.Status != active` | `ErrConflict` |
| 全局开关 | `cfg.AllowPackageDownload == false` | `ErrForbidden`（403 `DOWNLOAD_DISABLED`） |
| 根开关 | `root.DownloadEnabled == false` | `ErrForbidden` |
| 路径守卫 | 目标不在根内 / 符号链接 / 非普通文件或目录 | `ErrNotFound` |
| 大小 | 超过 `cfg.PackageMaxBytes` | `domain.ErrPayloadTooLarge`（413） |

handler：

```go
func (s *server) downloadPackage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(w, r)
	if !ok {
		return
	}
	stream, err := s.svc.OpenPackage(r.Context(), *p, domain.ModelID(r.PathValue("id")))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer stream.Reader.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+url.PathEscape(stream.Name)+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(stream.Size, 10))
	if _, err := io.Copy(w, stream.Reader); err != nil {
		s.cfg.Logf("httpapi: stream package %s: %v", r.URL.Path, err)
	}
}
```

验收测试（`tests/acceptance/m5_download_test.go`）必须确认：
关闭时 403 且**响应体不含路径信息**；开启后 200、字节数与源文件一致、`Content-Disposition` 含附件名；
不可见版本 → 404；审计表里有 `model.package_download`。

### Task 9 细节

纯逻辑（`web/src/features/detail/versions.ts` + `.test.ts`）：

```ts
export function orderVersions(items: ModelVersion[]): ModelVersion[] // versionSort 降序，同值 updatedAt 降序
export function pickDefault(items: ModelVersion[]): ModelVersion | undefined // 优先 isCurrent，否则第一个
export function downloadState(args: { enabled: boolean; published: boolean }): "enabled" | "disabled" | "hidden"
```

断言：`1.10` 排在 `1.9` 前；`isCurrent` 优先；`enabled=false && published=true` → `"hidden"`；
`published=false` → `"disabled"`（显示原因而不是按钮）。

### Task 10 细节

七个断言逐条对应一个 `t.Run`，每条失败信息必须打印实际值（组键、版本号、计数、状态码）。
复用 `tests/acceptance/harness_test.go` 的 `env`/`session`；建 3 个版本用 `writePlainModelDir`
分别写到 `root/模型_1.0`、`root/模型_1.9`、`root/模型_1.10`（目录名即版本来源）。

### Task 11 细节

CLI：

```bash
ymm groups list                      # 组 id / 标题 / 成员数 / 版本号
ymm groups merge <groupId> <modelId>...
ymm groups split <groupId> <modelId>...
ymm groups rename <groupId> "新标题"
ymm backfill-groups [--batch 500]    # 手动触发回填（启动时也会自动跑一次）
```

文档三处：runbook 新增「版本组与下载」小节；release-notes 写明**列表条数语义变化**与下载默认关闭；
README 的 CLI 表加两行。
