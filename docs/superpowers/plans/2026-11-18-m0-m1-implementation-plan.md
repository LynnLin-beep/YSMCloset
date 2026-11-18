# YMM M0+M1 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 交付可运行的 YMM 服务骨架：M0 契约冻结与可行性验证 + M1 库/检索/授权闭环，Linux 侧全部验收通过。

**Architecture:** Go 单进程 Web 服务（`net/http` + `modernc.org/sqlite`）同源提供 REST/SSE 与嵌入式前端；解析由独立 `ymm-worker` 子进程在受限暂存区完成；授权判定只在服务端，可见性 SQL 只在 `persistence/sqlite/visibility.go` 组装。

**Tech Stack:** Go 1.26.11（固定）、modernc.org/sqlite v1.62.0（SQLite 3.54.1，FTS5/WAL 已实测）、React + TypeScript + Vite + Three.js、crypto/rand、golang.org/x/crypto/argon2。

**Spec:** `docs/superpowers/specs/2026-11-18-ysm-model-manager-design.md`（执行时两文一起读；spec 有约束力，本计划只做拆解）

## Global Constraints

- Go 版本固定 **1.26.11**；模块路径 `github.com/ysm-model-manager/ymm`；**CGO_ENABLED=0**（不得引入 cgo 依赖）。
- SQLite 驱动固定 `modernc.org/sqlite v1.62.0`；SQLite 特性基线 **FTS5 + WAL**（已实测通过：`prefix match rows: 1 / journal_mode: wal / sqlite_version: 3.54.1`）。
- 所有构建、缓存、临时目录必须落在仓库内（`.toolchain/`）：本机 `$HOME` 不可写、`/tmp` 为 noexec。统一用 `. scripts/env.sh` 取得环境。
- 时间戳一律 UTC 微秒整数存库；排序固定 `updated_at DESC, model_id ASC`。
- 授权：`可读 = 已认证且 active AND published AND source active AND ∀受限标签 t: groups(p) ∩ allowed(t) ≠ ∅`；空 `allowed(t)` 表示任何人不可读。**管理员角色不带来受限资产读取权**。
- 错误映射固定：不可见/不存在 → `404`；角色不足 → `403`；`If-Match`/row_version 冲突 → `412`；游标失效 → `409 CURSOR_STALE`；验证失败 → `422`；限速 → `429`；未认证 → `401`。
- 响应头固定 `Cache-Control: private, no-store`；Cookie `HttpOnly; SameSite=Lax; Path=/`（HTTPS 加 `Secure`）。
- 资源上限（硬编码默认值）：目录深 16、ZIP 10,000 项、单包输入 512 MiB、解压 1 GiB、单项 128 MiB、纹理 4096²/张且总像素 ≤ 64M、骨骼 1024、单 worker 512 MiB/30 s、并发 worker 2、批量打标 100。
- 首版纹理仅 `image/png`、`image/jpeg`；IR 中 `MediaType` 限这两种。
- 前端：模型文字按纯文本渲染，禁止加载模型声明的远程 URL，CSP 收紧；不预取不可见资产。
- **提交纪律**：所有 shard **不执行 git 命令**（并行会争抢索引）；由 lead 统一 review + commit。
- 平台口径：本环境只能验收 Linux x64；Windows 11 x64 与 OCI 打包记为 **未验证**，写入发布说明，代码保持纯 Go 可交叉编译。

## Frozen Contracts (do not modify without "contract:" commit)

| 文件 | 内容 |
|---|---|
| `internal/domain/*.go` | 领域类型、枚举、哨兵错误、`VisibilityFilter` |
| `internal/app/ports.go` | `Store`/`Tx` 与 12 个仓储接口（适配器唯一实现点） |
| `internal/app/service.go` | `Service` 接口：httpapi 唯一入口 |
| `api/openapi.yaml` | REST `/api/v1` 契约 |
| `api/preview-ir.schema.json` | ModelIR v1 |
| `api/worker-protocol.md` | worker 协议 v1 |
| `internal/persistence/sqlite/migrations/0001_init.sql` | 初始 schema |

适配器构造函数契约（shard 必须原样提供，供 lead 在 `internal/app` 组装）：

```go
sqlite.Open(path string) (*sqlite.DB, error)      // (*sqlite.DB) 实现 app.Store；Close() error
identity.NewHasher() app.PasswordHasher            // Argon2id，参数见 docs/operations
identity.NewSessionIssuer() app.SessionIssuer      // 32 字节随机令牌 + sha256 摘要
policy.New(clock app.Clock) *policy.Evaluator      // Resolve(ctx, tx, principal) / Check(...)
search.NewParser() *search.Parser                  // Parse(raw string) (domain.SearchSpec 词法部分, error)
scanner.New(deps scanner.Deps) *scanner.Scanner    // Reconcile(ctx, rootID, mode) (domain.ScanReport, error)
jobs.New(store app.Store, clock app.Clock, ids app.IDGen) *jobs.Queue
formats.NewRegistry() *formats.Registry            // Probe/Decode 通过 worker
preview.NewValidator() *preview.Validator          // Validates(ir []byte) ([]diagnostic, error)
```

## Shard Map (disjoint write scopes)

| Shard | 写作用域（独占） | 任务 |
|---|---|---|
| S1 | `internal/persistence/sqlite/**` | T3 迁移器、仓储实现、可见性 SQL、FTS 维护 |
| S2 | `internal/identity/**`, `internal/policy/**` | T4 身份与会话、T5 可见集解析与单条判定 |
| S3 | `internal/catalog/**`, `internal/search/**` | T6 目录用例、T7 检索词法与游标 |
| S4 | `internal/scanner/**`, `internal/jobs/**` | T8 对账、T9 作业队列 |
| S5 | `internal/formats/**`, `internal/preview/**`, `cmd/ymm-worker/**` | T10 容器探测/解码与沙箱门控、T11 IR 校验与发布 |
| S6 | `internal/httpapi/**` | T12 REST/SSE/中间件/DTO/错误映射 |
| S7 | `web/**` | T13 前端与查看器（含 IR/UV/pivot golden） |
| Lead | `internal/app/**`(ports 之外)、`cmd/ymm/**`, `scripts/**`, `.github/**`, `tests/**`, `docs/**`, `fixtures/**` | 契约、组装、验收、CI、文档 |

---

## Task T3（S1）：持久层与迁移

**Files:** `internal/persistence/sqlite/{db.go,migrate.go,identity.go,sessions.go,models.go,revisions.go,tags.go,policies.go,roots.go,sources.go,jobs.go,artifacts.go,audit.go,settings.go,visibility.go,search.go}`, `internal/persistence/sqlite/*_test.go`

**Interfaces:** 实现 `app.Store` 全部方法（见 `internal/app/ports.go`）；导出 `Open(path string) (*DB, error)`。

**关键要求**
1. 打开连接：`?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)`，`SetMaxOpenConns(1)`（SQLite 单写；读也走同一池以保证代次一致）。
2. 迁移器：`//go:embed migrations/*.sql`，按文件名序应用，记录 `schema_migrations`，重复启动幂等。
3. `visibility.go` 是可见性谓词的**唯一**实现点，导出：
   `func visibleClause(vis domain.VisibilityFilter) (sql string, args []any)`，
   语义：`m.state='published' AND s.status='active' AND NOT EXISTS (受限标签未被满足)`；
   无策略标签不增加限制；`GroupIDs` 为空时任何受限标签都不满足。
4. `SearchVisible`：FTS5 前缀 + CJK 字面子串（`LIKE '%…%'`）+ 分面筛选（类型内 OR、类型间 AND）；返回 `Limit+1` 判页；分面计数**忽略自身分面筛选**、保留关键词与其他分面；计数只统计可见集合。
5. `Enqueue` 依赖 `idx_jobs_dedupe_active` 唯一索引实现去重（冲突时查回已有 ID，`created=false`）。
6. `Finish` 用 `WHERE id=? AND lease_owner=?` 做 CAS，影响 0 行返回 `domain.ErrPreconditionFailed`。
7. `PatchMetadata`/`SetState`/`Publish` 递增 `row_version`/`catalog_epoch` 必须与写入同事务；`PatchMetadata` 的期望版本不符返回 `domain.ErrPreconditionFailed`。
8. 时间戳存取辅助 `micro(t time.Time) int64` / `fromMicro(int64) time.Time`。

**Tests（先写失败用例）**
- 迁移幂等：连续两次 `Open` 不报错，`schema_migrations` 只有 1 行。
- 可见性矩阵：组 A/B 两个受限标签、无组/仅 A/仅 B/A+B/空允许集五种主体的可见集合与 `CountVisibleWithTag`。
- 分面语义：选中 author=X 时 author 分面不受自身筛选影响，但 work 分面受其影响。
- 去重：同 `dedupe_key` 二次入队返回同 ID；作业结束后可再次入队。
- 租约：过期后可被另一 owner 领走；旧 owner `Finish` 返回 `ErrPreconditionFailed`。
- FTS：`小狐` 走字面子串命中；`mik*` 前缀命中；`models_fts` 行数随模型增删同步。

**Acceptance:** `go test ./internal/persistence/sqlite/... -race -count=1`

## Task T4+T5（S2）：身份、会话与授权

**Files:** `internal/identity/{hasher.go,session.go,password.go}`, `internal/policy/{policy.go,policy_test.go}`

**Interfaces:** 构造函数见上；`policy.Evaluator` 提供
`Resolve(ctx, tx app.Tx, p domain.Principal) (domain.VisibilityFilter, error)` 与
`Check(ctx, tx app.Tx, p domain.Principal, model *domain.Model, tags []domain.Tag, policies []domain.TagPolicy) domain.Decision`。

**关键要求**
1. Argon2id：`t=3, m=64MiB, p=2, salt=16B, key=32B`，编码为 PHC 字符串；`Verify` 常量时间比较；错误口令也必须耗时（防用户枚举）。
2. 会话令牌：32 字节 `crypto/rand`，base64url 无填充；持久化只存 sha256 摘要；`Issue()` 返回明文+摘要，`Digest()` 供中间件查表。
3. `Resolve`：读取用户组与全部 `tag_policies`，构造 `VisibilityFilter`（含 `policy_epoch`、`catalog_epoch`）。
4. `Check`：对模型的每个标签查策略，空允许集 → 拒绝；无策略 → 放行；`Reason` 用稳定码（`TAG_GROUP_UNMET`、`NOT_PUBLISHED`、`SOURCE_MISSING`）。

**Tests**
- PHC 编码往返；错误口令失败且耗时与正确口令同量级（±3x）。
- 令牌摘要稳定、明文不落库（用临时 DB 断言）。
- `Resolve` 对无组用户返回空组集；`Check` 在空允许集下恒拒绝，在 A+B 双标签下需要两组同时满足。

**Acceptance:** `go test ./internal/identity/... ./internal/policy/... -race -count=1`

## Task T6+T7（S3）：目录用例与检索词法

**Files:** `internal/catalog/{metadata.go,review.go,bulk.go,tags.go}`, `internal/search/{parser.go,cursor.go,normalize.go}` + 各自测试

**Interfaces**
```go
// catalog：只依赖 app.Tx（由调用方传入事务）
func (s *Service) Patch(ctx context.Context, tx app.Tx, p domain.Principal, id domain.ModelID, expected int64, patch domain.MetadataPatch) (*domain.Model, error)
func (s *Service) Review(ctx context.Context, tx app.Tx, p domain.Principal, rev domain.RevisionID, expected int64, dec domain.ReviewDecision) error
func (s *Service) BulkTag(ctx context.Context, tx app.Tx, p domain.Principal, req app.BulkTagRequest) (*app.BulkTagResult, error)

// search
func (p *Parser) Parse(raw string, f domain.Filters, limit int) (domain.SearchSpec, error)
func (c *Codec) Encode(pos domain.CursorPosition) string
func (c *Codec) Decode(s string) (domain.CursorPosition, error)          // 损坏 -> domain.ErrCursorStale
func (c *Codec) Validate(pos domain.CursorPosition, hash string, p domain.Principal, pe, ce int64) error
func FilterHash(f domain.Filters, rawQuery string) string                 // 稳定序列化后 sha256
```

**关键要求**
1. 归一：NFKC → Unicode casefold → 空白折叠；长度上限 200 字符；筛选条件总数上限 20。
2. 词法：ASCII/拉丁词进 `PrefixTerms`；含 CJK 或长度 < 3 的单元进 `CJKLiterals`；两者都空但 `raw` 非空 → 仍走 CJK 分支（避免漏检）。
3. 游标：base64url(JSON)，含 `updatedAtMicro/modelId/filterHash/userId/policyEpoch/catalogEpoch`；任何不匹配 → `domain.ErrCursorStale`；绑定用户，换人即失效。
4. `Patch`：普通字段只允许显示名与**非受限**标签；尝试修改受限标签 → `domain.ErrForbidden`；版本不符 → `domain.ErrPreconditionFailed`；成功同时重算 `search_key`。
5. `Review`：批准必须给 `ratingTagId`（且类型为 `rating`），否则 `domain.NewValidation`；批准后发布候选版本并递增目录代次；拒绝保持索引但撤销发布。
6. `BulkTag`：整批原子；任一对象不可编辑/版本不符则整批失败（`412` 优先于 `403` 的判定顺序需与 httpapi 一致：先 404 后 403 后 412）。

**Tests**
- `Parse`：中文、日文、混合、超长、空串、纯符号、`-`/`*`/引号注入（必须作为字面处理，不进 FTS 语法）。
- 游标：跨用户、跨筛选、跨代次全部 `ErrCursorStale`；正常续页稳定无重复无遗漏。
- `Patch` 受限标签被拒；`Review` 缺分级被拒；`BulkTag` 部分失败整批回滚。

**Acceptance:** `go test ./internal/catalog/... ./internal/search/... -race -count=1`

## Task T8+T9（S4）：对账与作业队列

**Files:** `internal/scanner/{scanner.go,digest.go,walk.go}`, `internal/jobs/{queue.go,worker.go}` + 测试

**Interfaces**
```go
func (s *Scanner) Reconcile(ctx context.Context, rootID domain.RootID, mode Mode) (domain.ScanReport, error)
func (q *Queue) Enqueue(ctx context.Context, spec domain.Job) (domain.JobID, bool, error)
func (q *Queue) Run(ctx context.Context, owner string, fn func(context.Context, *domain.Job) error) error
```

**关键要求**
1. 遍历以受信目录句柄为锚（`os.OpenRoot`/`filepath` 校验）；拒绝符号链接、junction、UNC/绝对路径、条目穿越、规范化冲突（含大小写）。
2. 快速比较 `(kind,size,mtime)`；变化才计算摘要：文件用 SHA-256，目录用「按规范相对路径排序的条目摘要」。
3. 只有 `Complete=true` 的完整对账才调用 `MarkMissingNotSeen`；遍历错误使 `Complete=false` 且不标记 missing。
4. 发现候选包目录后不对其子资产重复登记。
5. `Queue.Run`：`Claim` → 心跳 `Renew`（1/3 租期）→ 执行 → `Finish`；panic 转失败而不崩进程；`RequeueExpired` 在空闲循环调用。
6. 重试口径：仅 `ErrorTransient` 且 `attempts < 3` 自动重排；其余直接 `failed`。

**Tests**
- 合成目录样本（含嵌套包目录、大小写冲突名、符号链接、超深路径）→ 候选计数与 missing 语义正确。
- 中断恢复：作业执行中被杀，租约过期后可重领且不重复入队。
- `Complete=false` 时已有来源不被标 missing。
- 摘要稳定：同内容两次计算一致；目录条目顺序无关。

**Acceptance:** `go test ./internal/scanner/... ./internal/jobs/... -race -count=1`

## Task T10+T11（S5）：格式探测、worker 与 IR 发布

**Files:** `internal/formats/{registry.go,plaindir.go,plainzip.go,probe.go,worker.go,limits.go}`, `internal/preview/{validator.go,publish.go,ir.go}`, `cmd/ymm-worker/main.go` + 测试与 `testdata/`

**Interfaces**
```go
func (r *Registry) Probe(ctx context.Context, src formats.BoundedSource) (formats.FormatMatch, error)
func (r *Registry) Decode(ctx context.Context, snap formats.SourceSnapshot, lim formats.Limits) (formats.DecodeResult, error)
func (v *Validator) Validate(ir []byte) ([]domain.Diagnostic, error)
func (p *Publisher) Publish(ctx context.Context, tx app.Tx, rev domain.RevisionID, expectedGen int64, bundle preview.Bundle) error
```

**关键要求**
1. `Probe` 只看签名/结构（`geometry.*.json`、`manifest.json`、`ysm` 魔数），扩展名仅作线索；返回 `family/version?/confidence/evidence`，未知新版本标 `unknown` 而不是损坏。
2. `plainzip`：校验容器清单与包根；多候选根 → `AMBIGUOUS_ROOT`；限制项数与解压量，**不递归解嵌套归档**。
3. worker 启动：`exec.CommandContext`，stdin/stdout 单行 JSON，stderr 收集为日志；超时杀进程**树**；stdout 上限 8 MiB；`TMPDIR` 指向暂存区。
4. 沙箱门控：`platform.CanSandbox()` 为 false（当前 Linux 无 userns/独立身份）时，decode 路径默认关闭，只允许 probe+索引，返回带 `UNTRUSTED_DECODE_DISABLED` 诊断；环境变量 `YMM_UNTRUSTED_DECODE=on` 才启用，且启动日志明确告警。
5. 发布：校验 IR（JSON Schema + 骨骼拓扑 + 唯一 ID + 资源引用 + 数值有限/范围）→ 写同卷暂存 → 原子 `rename` → 事务内登记 `preview_artifacts` + `SetCapability`；`expectedGen` 不符 → `domain.ErrPreconditionFailed`。
6. IR 归一：右手系 Y 向上、16 单位 = 1 显示单位、弧度/秒；适配器负责原坐标与 pivot 变换；旋转顺序与 UV 镜像用 golden 锁定。

**Tests**
- `plaindir` 与 `plainzip` 对同一内容产生**语义一致**的 IR（golden 对比，忽略资源顺序）。
- 合成破损动画：静态能力仍 `ok`，轮盘能力 `partial` + 诊断码（不崩溃）。
- 路径穿越 ZIP（`../evil`）、10,001 项、解压炸弹 → 对应错误类与诊断码，无文件写出暂存区。
- IR 校验：缺骨骼父节点、重复 ID、`NaN`、越界资源引用、未知 `schema` 全部被拒。
- 沙箱关闭时 `Decode` 返回 `UNTRUSTED_DECODE_DISABLED`。

**Acceptance:** `go test ./internal/formats/... ./internal/preview/... -count=1` 且 `go build ./cmd/ymm-worker`

## Task T12（S6）：HTTP 层

**Files:** `internal/httpapi/{server.go,router.go,middleware.go,errors.go,auth.go,library.go,admin.go,review.go,sse.go,dto.go}` + 测试

**Interfaces:** `func New(svc app.Service, cfg Config) http.Handler`；路由与 `api/openapi.yaml` **逐条对齐**。

**关键要求**
1. `net/http` 的 `ServeMux` 模式路由（Go 1.22+），不引第三方 router。
2. 中间件链：requestID → recover（不泄漏栈）→ `Cache-Control: private, no-store` → 认证（Cookie → `app.Service.Principal`）→ CSRF（写请求校验 `X-CSRF-Token` + `Origin`）→ 登录限速（按用户名+远端，令牌桶）。
3. 错误映射只依赖 `errors.Is` 的哨兵值；`domain.ErrNotFound` 与不可见统一 404；不把内部错误文本回显给客户端；`details` 只来自 `domain.ValidationError`。
4. `If-Match` 解析强 ETag `"m-<id>-<rowVersion>"`，缺失或格式错 → `domain.ErrPreconditionFailed`。
5. SSE：`text/event-stream`，订阅前重新授权；会话失效或策略代次变化即关闭；禁止全局广播。
6. 二进制资源：`Content-Type` 白名单（png/jpeg）+ `X-Content-Type-Options: nosniff`；CSP 头在 HTML 响应上设置。
7. 请求体上限 1 MiB；`413`；CSP/安全头集中在一个 `securityHeaders` 中间件。

**Tests（`httptest` + fake `app.Service`）**
- 路由表与 OpenAPI 路径/方法一一对应（用 yaml 解析后比对，防漂移）。
- 401/403/404/409/412/413/422/429 全部分支各一条用例。
- CSRF：缺 token / 错 Origin / 正确 token 三种。
- 不可见资源返回 404 且响应体不含资源存在性线索。
- ETag 生成与解析；过期 ETag → 412。
- SSE 在权限撤销后关闭连接（fake 触发策略代次变化）。

**Acceptance:** `go test ./internal/httpapi/... -race -count=1`

## Task T13（S7）：前端与查看器

**Files:** `web/{package.json,tsconfig.json,vite.config.ts,index.html}`, `web/src/{main.tsx,app.tsx,api/,pages/,features/,viewer/}`, 测试 `web/src/**/*.test.ts(x)`

**关键要求**
1. Vite + React + TS；`npm`/`pnpm` 用 `. scripts/env.sh` 里的缓存目录；`pnpm build` 输出 `web/dist`。
2. API 客户端从 `api/openapi.yaml` 生成（`openapi-typescript` 或等价），不手写重复类型；不在前端复制权限规则。
3. 页面：登录、检索（关键词+五类分面+游标续页）、详情（能力标记、诊断、标签）、审核队列（脱敏条目渲染）、账户/组、标签策略、审计。
4. 查看器：Three.js 加载 ModelIR v1；旋转/缩放/重置/自动取景；切换贴图变体；轮盘菜单（键盘可访问 + 有限槽位 + 禁用原因）；`partial` 明确显示。无 WebGL2 时降级为静态缩略图/占位，保留检索与详情。
5. 纯文本渲染模型文字；CSP 下不加载模型声明的远程 URL；控制器/AST 用受限求值，不用 `eval`。
6. `web/src/viewer/math.ts` 与 `uv.test.ts`：pivot/UV 变换的纯函数 golden 测试（不依赖 WebGL），供 M0「合成目录样本显示正确 pivot/UV」验收。

**Tests:** `pnpm test`（vitest）：UV 镜像、pivot 变换、四元数/欧拉顺序、游标分页状态机、分面选择器 OR/AND 语义。

**Acceptance:** `pnpm -C web build && pnpm -C web test`

---

## Lead Tasks（T1/T2/T14/T15/T16）

- **T1 工具链**：`scripts/bootstrap-toolchain.sh` + `scripts/env.sh` + `docs/compat/toolchain.md`（版本、sha256、已实测结论）。✅ 已完成主体。
- **T2 契约**：domain/ports/service/openapi/IR schema/worker 协议/DDL。✅ 已完成主体。
- **T14 组装与验收**：`internal/app/{app.go,usecases_*.go}`、`cmd/ymm/main.go`（`serve/scan/doctor/backup/restore/user-init`）、`tests/acceptance/*`：五种身份 × 全 API、双受限标签、404/403/412/409、重扫与中断恢复不重复入库。
- **T15 运维产物**：`packaging/systemd/ymm.service`、OCI 说明、备份恢复演练脚本；`docs/operations/{runbook,release-notes}.md`，发布说明逐格式标注 `仅索引/静态/轮盘部分/轮盘已验收/未验证` 与平台矩阵（Linux 已验收、Windows/OCI 未验证）。
- **T16 CI**：`scripts/ci.sh`（vet + test -race + 交叉编译三目标 + web build/test + 路由契约检查）与 `.github/workflows/ci.yml`。

## M0 / M1 验收清单（lead 在 T14 后逐条取证）

M0
- [x] `go build ./...` 与三目标交叉编译（linux/amd64、windows/amd64、linux/arm64）通过。
- [x] 空服务 `ymm serve` 启动、`/healthz` 返回最小状态、`Cache-Control` 头正确。
- [x] 无桌面 Linux 通过 `curl`（等同远程浏览器）完成登录 → 检索 → 详情。
- [x] 合成目录样本 pivot/UV golden 通过（Go IR golden + 前端数学 golden）。
- [x] 沙箱不可用时 decode 默认关闭并给出 `UNTRUSTED_DECODE_DISABLED`（有测试与文档）。
- [x] `scripts/ci.sh` 全绿。

M1
- [x] 至少五种身份覆盖整条 API（无组 viewer、仅 A、仅 B、A+B、admin；另加禁用账户）。
- [x] 同一模型兼中两个受限标签时，缺任一组即不可见（列表、详情、搜索计数、联想、分面、资源、SSE、待审路由）。
- [x] 并发编辑：过期 `row_version` → `412`；批量打标部分失败整批不生效。
- [x] 重扫与中断恢复不重复入库；旧代次不得发布（`Publish` CAS）。
- [x] 游标跨用户/跨筛选/跨代次 → `409 CURSOR_STALE`。
- [x] `docs/operations/release-notes.md` 列明已通过/部分/仅索引/未验证。

取证位置：`tests/acceptance`（6 个端到端用例）、`docs/compat/toolchain.md`（工具链/沙箱实测）、`docs/operations/release-notes.md`（矩阵与未验证项）。
未验证项（Windows 运行、OCI、真实浏览器 WebGL、`.ysm` 解码、性能基线）已在 release notes 明示，不在此勾选。
