# 运维手册（M1）

适用版本：M1（Linux x64 已验收；Windows 11 x64 与 OCI 打包**未验证**，见 release-notes）。

## 1. 首次部署

```bash
# 1) 工具链（仅开发机需要；发行包含编译产物）
scripts/bootstrap-toolchain.sh

# 2) 编译
. scripts/env.sh
go build -o bin/ymm ./cmd/ymm
go build -o bin/ymm-worker ./cmd/ymm-worker

# 3) 初始化管理员（一次性口令，仅打印一次）
bin/ymm user-init --data-dir /var/lib/ymm --username admin

# 4) 启动（默认只监听 loopback）
bin/ymm serve --addr 127.0.0.1:8080 --data-dir /var/lib/ymm
```

硬性要求：

- 数据目录与 SQLite 文件**不得**放在 SMB/NFS（设计稿 §2）。放在本地磁盘。
- 源模型目录以运行账号的只读权限挂载；服务从不回写源目录。
- 默认 loopback 监听；对外暴露走同机 HTTPS 反代或 SSH 隧道，反代必须精确配置可信代理与外部 Origin。
- 不使用默认密码、不开放匿名注册。

## 2. 日常运维

| 操作 | 命令 | 说明 |
|---|---|---|
| 健康检查 | `curl -slocalhost:8080/healthz` | 只返回最小状态，不暴露库存量 |
| 新增根目录 | 管理界面 → 根目录 → 新建 | 需要管理员；随后触发扫描 |
| 扫描对账 | `POST /admin/roots/{id}/scans` | 异步；返回 jobId，SSE 订阅状态 |
| 诊断 | `bin/ymm doctor` | 打印沙箱能力、数据库、迁移版本 |
| 备份 | `bin/ymm backup --out /backup/ymm-$(date +%F).db` | SQLite 在线一致性快照 |
| 恢复 | `bin/ymm restore --in … --data-dir …` | 恢复后对账源目录并失效旧会话 |

## 3. 备份与恢复口径

- 备份包含：SQLite 一致性快照（标签、审核记录、账户、策略、作业）+ 配置。
- **不**包含：源模型资产（由运维另行备份）、预览缓存（可重建）。
- 恢复后必须：对账源目录（标记 missing）、失效全部旧会话、重新校验授权绑定。
- 演练脚本：`scripts/backup-restore-drill.sh`（在临时目录里完成备份→破坏→恢复→校验）。

## 4. 安全要点

- 会话 Cookie：`HttpOnly; SameSite=Lax; Path=/`；生产 HTTPS 必须加 `Secure`。
- 写请求校验 CSRF token 与 `Origin`；登录按用户名+远端限速。
- 口令 Argon2id（t=3, m=64 MiB, p=2），参数随硬件校准并记录在案。
- 响应统一 `Cache-Control: private, no-store`；不预取不可见资产。
- 不可见资源与不存在资源统一 404；管理员角色**不**带来受限资产读取权。
- 审计不含 token、完整本机路径与资产正文。
- 不可信解码默认关闭（`UNTRUSTED_DECODE_DISABLED`）：M1 只做探测与索引。
  启用需要先实现并验证受限启动器，见 `docs/compat/toolchain.md`。

## 5. 故障处置

| 症状 | 排查 | 处置 |
|---|---|---|
| 扫描后无新模型 | `bin/ymm doctor`；查看作业 `lastError` | 检查根目录权限、路径是否在禁用类型（SMB/NFS） |
| `CURSOR_STALE` 反复 | 策略或目录代次频繁变化 | 属预期；前端应重置游标重新查询 |
| 登录 429 | 限速触发 | 等待窗口或按运维流程放行；不要关闭限速 |
| 预览 404 | 能力为 `indexed` 或版本未发布 | 属预期（仅索引路径），不是故障 |
| 作业卡 running | 租约过期 | 队列会自动 `RequeueExpired`；确认 worker 未挂死 |

## 6. 可信根（trusted root）：解码的唯一可用路径

本版**没有**可用的受限沙箱（实测 `CLONE_NEWUSER` 被容器策略拒绝），因此未标记可信的根
只做索引、不产出预览。要让某批模型可预览，管理员必须显式担保：

```bash
# 1) 建根时声明可信
curl -b cookie -X POST /api/v1/admin/roots \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $CSRF" \
  -d '{"path":"/srv/models/own","label":"自建","trusted":true}'

# 2) 或对既有根改标记（写审计 root.trust）
curl -b cookie -X PATCH /api/v1/admin/roots/<rootId> \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $CSRF" \
  -d '{"trusted":true}'
```

安全含义（务必周知）：

- 可信根里的模型会被**直接解码**（等价于操作员自己执行该文件）。只对自建、已审核、
  或来源可追责的目录开启。
- 每次解码都会在能力诊断里带 `TRUSTED_DECODE_WITHOUT_SANDBOX`，审核页可见；
  `root.trust` 变更记录在 `GET /admin/audit`。
- 撤销可信（`trusted:false`）后，**新**扫描/ingest 立即回到 index-only；
  已发布的预览记录不会被自动删除——如需收回，请下架模型或删除对应版本。
- 不要把公共下载目录、未审核的社区合集直接标记为可信。

---

# 存储后端：MariaDB（2026-11-20 起）

存储已从 SQLite 迁到 MariaDB，见 `docs/adr/0001-storage-mariadb.md`。
**部署前提变了**：需要一个可用的 MariaDB 实例与账号；不再是「一个文件就是全部状态」。

## 7. 数据库准备

```bash
# 本仓库自带的开发/测试实例（无需 root、不写系统目录）
scripts/bootstrap-mariadb.sh      # 首次：下载 16 个 .deb 并解压到 .toolchain/mariadb
scripts/mariadb.sh start
scripts/mariadb.sh initdb         # 建库 ymm + 账号 ymm/ymm（幂等）
scripts/mariadb.sh dsn            # 打印 Go 用的 DSN
```

生产环境用自己的 MariaDB（10.11+）：

```sql
CREATE DATABASE ymm CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'ymm'@'%' IDENTIFIED BY '<强口令>';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, ALTER, INDEX, REFERENCES ON ymm.* TO 'ymm'@'%';
```

要点：

- **必须 `utf8mb4_bin`**：归一由应用层做（NFKC + casefold），数据库层不要再做大小写/重音折叠。
- 字符集在库级固定；客户端 DSN 也声明 `charset=utf8mb4&collation=utf8mb4_bin`。
- 迁移在服务启动时自动执行（`schema_migrations` 表），需要建表权限。
- 数据库连接串通过 `--db-dsn` 或 `YMM_DB_DSN` 提供；**没有**隐式默认值。

## 8. 启动与健康检查

```bash
bin/ymm serve --addr 127.0.0.1:8080 --data-dir /var/lib/ymm \
  --db-dsn "$YMM_DB_DSN"
curl -s localhost:8080/healthz          # 只返回最小状态
bin/ymm doctor --db-dsn "$YMM_DB_DSN"   # 沙箱能力、数据库连通性、表计数
```

- `--data-dir` 现在只保存**预览缓存**（IR/贴图），不再有数据库文件。
- 预览缓存可重建；数据库才是权威状态，**必须**纳入备份。

## 9. 备份与恢复

```bash
# 备份（一致性快照，不锁表）
bin/ymm backup --db-dsn "$YMM_DB_DSN" --out /backup/ymm-$(date +%F).sql

# 恢复（先停服；恢复后重新对账源目录）
bin/ymm restore --db-dsn "$YMM_DB_DSN" --in /backup/ymm-2026-11-20.sql
```

实现用 `mariadb-dump --single-transaction`（见 `cmd/ymm/dbadmin.go`）：

- 需要 `mariadb-dump` 与 `mariadb` 客户端在 PATH，或用 `YMM_MARIADB_DUMP` / `YMM_MARIADB_CLIENT` 指定；
- 备份**不含**预览缓存与源模型资产（前者可重建，后者由运维另行备份）；
- 恢复后必须：重新对账源目录、失效旧会话、重新校验授权绑定（同 SQLite 时代的要求）。

演练：`scripts/backup-restore-drill.sh`（会自行拉起本机 MariaDB 并建临时库）。

## 10. 与服务端的差异（务必注意）

| 方面 | SQLite（旧） | MariaDB（现） |
|---|---|---|
| 部署 | 单文件、零运维 | 需数据库实例与账号 |
| 写入 | 单连接串行，`MaxOpenConns(1)` | 多连接并发（InnoDB RR） |
| 检索 | FTS5 前缀 + CJK LIKE | `model_terms` 词元表（ASCII 词前缀 + CJK 二元组） |
| 备份 | `VACUUM INTO` | `mariadb-dump --single-transaction` |
| 单实例约束 | 数据库不可放 SMB/NFS | 不再是本项目的约束，交给数据库运维 |
| 任务去重 | 部分唯一索引 | 生成列 + 唯一索引 |

## 11. 选择存储后端（MariaDB 默认 / SQLite 备选）

```bash
# 默认：MariaDB
bin/ymm serve --db-dsn "$YMM_DB_DSN" --data-dir /var/lib/ymm

# 备选：SQLite 单文件（小规模、离线、单机演示）
bin/ymm serve --sqlite /var/lib/ymm/ymm.db --data-dir /var/lib/ymm
```

规则（`cmd/ymm/dbadmin.go: storageArgs`）：

- 显式 `--db-dsn` / `--sqlite` 优先于环境变量 `YMM_DB_DSN` / `YMM_SQLITE_PATH`；
- 两个显式参数**互斥**，同时给会直接报错；
- 都不给则报错，没有隐式默认值。

`ymm doctor` 会打印 `dbBackend` 与 `dbVersion`，便于确认连的是哪个库。

## 12. 从旧 SQLite 库迁移到 MariaDB

```bash
# 1) 干跑：只统计源库行数
bin/ymm migrate-from-sqlite --from /backup/ymm.db \
  --db-dsn "$YMM_DB_DSN" --dry-run

# 2) 真跑（目标库必须为空；非空需 --force）
bin/ymm migrate-from-sqlite --from /backup/ymm.db --db-dsn "$YMM_DB_DSN"

# 3) 如确需保留旧登录态（默认不迁移会话）
bin/ymm migrate-from-sqlite --from /backup/ymm.db --db-dsn "$YMM_DB_DSN" --include-sessions
```

迁移做的事：

1. 按外键顺序逐表搬运（`SET FOREIGN_KEY_CHECKS=0` 处理 models↔revisions 的循环引用）；
2. 回填 `model_terms` 词元索引（不搬就不能检索）；
3. 校验：逐表计数一致、无外键孤儿、模型词元齐备——任一不符即失败退出。

注意：

- **会话默认不迁移**：旧实例的登录态搬过去等于继续授权；用户需重新登录。
- 迁移**不搬预览缓存**（在 `--data-dir` 下，可重建）。
- 迁移完成后旧 SQLite 文件**不要删**，保留一个版本周期作为回滚点。

## 13. 回滚：从 MariaDB 搬回 SQLite

SQLite 仍是可配置的备选后端（ADR 0001「补充决定」1），所以"往前迁"必须有对等的"往回搬"。
回滚是**整库一次性搬运**，不是双写、不是在线切换：执行期间服务应当停写。

```bash
# 1) 干跑：只统计源库行数，连目标文件都不会创建
bin/ymm migrate-to-sqlite --to /var/lib/ymm/rollback.db \
  --db-dsn "$YMM_DB_DSN" --dry-run

# 2) 真跑（目标文件不存在会被创建并应用 SQLite 侧迁移；非空目标默认拒绝）
bin/ymm migrate-to-sqlite --to /var/lib/ymm/rollback.db --db-dsn "$YMM_DB_DSN"

# 3) 确需保留登录态（默认不迁移会话）
bin/ymm migrate-to-sqlite --to /var/lib/ymm/rollback.db \
  --db-dsn "$YMM_DB_DSN" --include-sessions

# 4) 启动在回滚库上
bin/ymm serve --sqlite /var/lib/ymm/rollback.db --data-dir /var/lib/ymm
```

回滚做的事：

1. 反向映射列名（`user_groups`→`groups`、`setting_key`→`key`），其余逐列照搬；
2. 单个 SQLite 事务写入（中断即整体回滚，不留半套数据）；
3. 外键推迟到 `COMMIT` 再检查（`PRAGMA defer_foreign_keys=ON`），解决 models↔revisions 的循环引用，
   提交时仍然强制校验；
4. 校验：逐表计数一致、无外键孤儿、**`models_fts` 行数 == `models` 行数**（证明 FTS5 触发器
   把索引建起来了，回滚后检索不是瞎的）。

注意：

- **`model_terms` 不搬**：SQLite 侧没有这张表，检索索引由 `models` 上的 FTS5 触发器自动重建。
  这不是丢数据——词元是 MariaDB 后端的实现细节，源模型名称与 `search_key` 都在。
- `--force` 只放弃"目标必须为空"的检查，**不会**清空目标库：同键数据会冲突失败。回滚每次都
  建议用一个新文件名（或以时间戳命名），别复用旧库。
- 回滚后 `--data-dir` 下的预览缓存仍是 MariaDB 时代的产物，按需重建；源模型资产不在库里。

## 14. 可恢复迁移与增量追加（正向）

### 14.1 `--checkpoint`：中断后继续

默认的正向迁移是**单事务**：失败整体回滚，安全但大库要重来。加上 `--checkpoint` 后改成
**每张表一个事务 + 提交后立刻落盘检查点**：

```bash
bin/ymm migrate-from-sqlite --from /backup/ymm.db --db-dsn "$YMM_DB_DSN" \
  --checkpoint /var/lib/ymm/migrate-2026-11-20.json

# 中途 Ctrl-C / 断连 / 目标库重启后：带同一个检查点重跑即可
bin/ymm migrate-from-sqlite --from /backup/ymm.db --db-dsn "$YMM_DB_DSN" \
  --checkpoint /var/lib/ymm/migrate-2026-11-20.json
```

- 检查点是 JSON（`tables.<表名>.{committed,done}` + 源/目标标识），可安全 `cat` 查看进度；
- 写入用"临时文件 + fsync + rename"，不会留下半个文件；
- 已 `done` 的表跳过；中断时正在写的那张表会整表重放（`INSERT ... ON DUPLICATE KEY UPDATE`
  全列覆盖，幂等）；
- `completed: true` 的检查点再跑会被**拒绝**，避免"以为在续跑其实又迁了一遍"；
- 换了源库/目标库/`--since` 再续跑也会被拒绝（否则结果不可解释）。

代价：**失去整次迁移的原子性**。带 `--checkpoint` 的迁移中途失败时，目标库处于"部分表已提交"
的状态，必须先续跑成功、或重建目标库，不能直接拿去启动服务。

### 14.2 `--since`：只搬新增审计事件（不是 CDC）

```bash
# 整库迁完之后，旧库又产生了一段时间的审计事件：只追加 at >= 该时间的行
bin/ymm migrate-from-sqlite --from /backup/ymm.db --db-dsn "$YMM_DB_DSN" \
  --since 2026-11-19T00:00:00Z --force
```

- 只对 append-only 表 `audit_events` 按 `at` 过滤；**其余表仍然全量重放**（幂等覆盖）；
- 审计事件的主键是不透明随机 ID（`aud_...`，128 位），按 `id` 幂等，所以边界上的重复行不会翻倍；
- **这不是 CDC**：源库里的 `UPDATE`/`DELETE` 不会被同步；`--since` 只是"把时间点之后新发生的
  审计事件补进去"。需要持续同步请等真正的复制/双写方案，别用这个跑常驻任务。

### 14.3 已知限制（诚实清单）

| 限制 | 影响 | 规避 |
|---|---|---|
| 检查点粒度是表，不是行 | 中断时正在写的那张表要整天重放 | 表都不大；真遇到超大表可先单独迁该表 |
| 检查点续跑要求源库/目标库/`--since` 完全一致 | 换了目标库就不能续 | 换目标库请用新的检查点文件 |
| `--checkpoint` 会削弱原子性 | 失败后目标库是"部分表已提交" | 续跑到 `completed: true`，或重建目标库 |
| `--since` 只覆盖 `audit_events` | 其他表不能增量 | 其他表本来就小；全量重放是幂等的 |
| `--since` 不是 CDC | 源库的 UPDATE/DELETE 不同步 | 只把它当作"补新增审计"工具 |
| 反向迁移没有检查点 | 中断后要整库重跑 | 回滚是单事务，中断不留半套数据，重跑即可 |
| 迁移期间不保证在线 | 读取源库时服务仍在写会漏行 | 迁移窗口停写，或迁完再补一次 `--since` |
| 会话默认不迁 | 用户需重新登录 | `--include-sessions`（会恢复旧登录态，慎用） |

---

# 部署形态、升级与回滚（M4 追加）

完整步骤、验证状态与已知问题见 **`docs/operations/deployment.md`**（M4 新建）。
本节只放运维必须知道的结论与入口，避免两份文档各说一套。

## 15. 三种部署形态一览

| 形态 | 状态 | 物料 | 一句话 |
|---|---|---|---|
| 桌面发行包（tar.gz / zip） | Linux x64 **已验证**；Windows **未验证** | `scripts/build-release.sh` 产出 `dist/release/*` | 解包即用：`bin/ymm` + `bin/ymm-worker` + `web/` |
| systemd（无头 Linux） | **未验证**（本机无 systemd） | `packaging/systemd/ymm.service` | 非特权账号、`ProtectSystem=strict`、只写数据目录 |
| OCI 容器 | **未验证**（本机无 docker） | `packaging/docker/{Dockerfile,compose.yaml,REVIEW.md}` | 多阶段构建，默认 distroless；容器内备份要用 `runtime-debian` target |

三种形态的共同前提没变：MariaDB 10.11+ 与 `YMM_DB_DSN`、`--data-dir` 可写且不在 SMB/NFS、
`--web-dir` **必须存在**（否则 `serve` 启动即 panic，见 deployment.md 问题 1）、
源模型目录只读、默认只监听 loopback。

## 16. 发布物与校验

```bash
. scripts/env.sh
scripts/build-release.sh            # 三目标交叉编译 + 前端构建 + tar.gz/zip + SHA256SUMS + VERSION.txt
cd dist/release && sha256sum -c SHA256SUMS
```

`VERSION.txt` 里逐个目标标了「已验收 / 未验收」，请不要在没有实机验收的情况下改这两个词的顺序。

## 17. 升级与回滚（硬约束）

```bash
# 升级前：记录 + 备份（备份不能省）
ymm doctor --json > /tmp/doctor-before.json
ymm backup --out /backup/ymm-pre-upgrade-$(date +%F).sql
ymm version            # 记下来，回滚时要拿回同一个二进制

# 升级：替换 bin/ 与 web/，保留数据目录与配置；首次启动自动应用未执行的迁移
# 升级后：doctor 看 migrations 与计数，/healthz 探活

# 回滚：停止服务 → 恢复备份 → 启动旧二进制 → 对账源目录 → 失效旧会话
ymm restore --in /backup/ymm-pre-upgrade-2026-11-20.sql
```

三条不能忘：

1. **没有 down 迁移**：回滚 = 恢复备份（`ymm restore` 会自动另存恢复前现场）。
2. **旧二进制 + 新 schema 不会被检测**：程序只跳过自己认识的迁移版本，版本错配必须靠
   发布记录人工控制。
3. **迁移可建表/加索引/补列，但不可回退**：新版本要加列必须新写
   `internal/persistence/mariadb/migrations/NNNN_*.sql`（alter 型写成 `ADD COLUMN IF NOT EXISTS` 以便重跑收敛），
   并单独演练；升级/回滚演练会自动把新迁移算进去，并在旧库上验证补列后旧数据仍可读。

演练（都跑在临时库里，不碰真实数据，可重复执行）：

```bash
scripts/backup-restore-drill.sh      # 备份 → 破坏 → 恢复 → 计数比对
scripts/upgrade-rollback-drill.sh    # 旧形态升库 → 校验 → 幂等 → 备份 → 破坏 → 恢复
```

## 18. 本次打包过程中发现的问题（摘要）

| # | 问题 | 影响 | 状态 |
|---|---|---|---|
| 1 | `--web-dir` 不存在时 `serve` panic（mux 路由冲突） | 镜像漏拷前端 / 路径写错 = 服务起不来 | 未修（`cmd/**` 不在 M4 写作用域）；systemd 单元与 Dockerfile 已加前置检查 |
| 2 | `--open` 是空操作 | 桌面形态不会自动开浏览器 | 未修，发行说明已如实写 |
| 3 | Windows 同目录找不到 worker（`workerPath()` 不补 `.exe`） | Windows 上预览会失败 | 未修；发行说明要求设 `YMM_WORKER_PATH` |
| 4 | 迁移无 down（可建表/加索引/补列） | 回退只能靠备份恢复 | 未修，文档与演练均已写明 |
| 5 | distroless 镜像无 `mariadb-dump` | 容器内 `ymm backup` 失败 | 已提供 `runtime-debian` target |
| 6 | `.dockerignore` 只在上下文根生效 | 不排除会把 4.2 GB `.toolchain/` 送进构建上下文 | 已在 REVIEW.md 与 deployment.md 写明用法 |
| 7 | `pnpm -C web build` 在干净检出上会因 `ERR_PNPM_IGNORED_BUILDS` 失败 | 发布脚本/镜像构建中断 | `build-release.sh` 自动回退到显式 `tsc`+`vite`；Dockerfile 用显式调用 |
| 8 | `ymm migrate-to-sqlite` 有实现但没在 `cmd/ymm/main.go` 分派 | 后端回退路径不可用（`未知子命令`，退出码 2） | 未修，见 deployment.md §7 |
| 9 | systemd 的 `RestrictNamespaces=yes` 会连带关掉沙箱解码 | 未标记可信的根退回“只索引”，容易被误报成预览故障 | 单元文件已注明；要沙箱解码改 `RestrictNamespaces=~user`（未验证） |

---

## 19. 文件名 ↔ 自定义标签同步（ADR 0002）

这个功能会**重命名源目录里的文件**，因此默认关闭、默认只预演。

### 开启

```bash
# 1) 逐根开启（会重命名该根下的源文件）
curl -b cookie -X PATCH /api/v1/admin/roots/<rootId> \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $CSRF" \
  -d '{"filenameTags":true}'
```

### 执行一次同步（先预演）

```bash
# 预演：只报告，不改文件也不改库
bin/ymm tags-sync --db-dsn "$YMM_DB_DSN" --data-dir /var/lib/ymm --root /srv/models

# 确认无误后应用
bin/ymm tags-sync --db-dsn "$YMM_DB_DSN" --data-dir /var/lib/ymm --root /srv/models --apply
```

也可以用 HTTP（默认同样是预演）：

```bash
curl -b cookie -X POST /api/v1/admin/roots/<rootId>/filename-sync \
  -H 'Content-Type: application/json' -H "X-CSRF-Token: $CSRF" \
  -d '{"apply":false}'
```

### 语义（务必看）

| 情况 | 行为 |
|---|---|
| 文件名 `aa_bb.ysm` | 给模型补 custom 标签 `aa`、`bb`（已存在的跳过） |
| 文件名 `bb_aa.ysm` | 首次同步会规范成 `aa_bb.ysm`（词元升序），之后稳定 |
| 给模型加标签 `cc` | 源文件重命名为 `aa_bb_cc.ysm`（同目录内） |
| 移除标签 `cc` | 文件名改回 `aa_bb.ysm` |
| 目标名已存在 | 拒绝覆盖，报告 `TARGET_EXISTS`；标签变更仍生效 |
| 模型没有 custom 标签 | 文件名保持不动（不会只剩扩展名） |
| 根未开启同步 | 报告 `DISABLED`，不改任何东西 |

### 运维注意

- **改名会改变源目录内容**：源目录的备份策略必须覆盖这一点（不能假设"只读"）。
- 同名冲突按文件系统规则判定；大小写不敏感文件系统（Windows/macOS）上 `AA` 与 `aa` 视为同名。
- 单实例假设：两个实例同时开同一根会互相抢着改名。
- 审计里查 `source.rename` 可追溯每一次改名。
- 受限标签（rating 等）**不参与**文件名同步：它们只在库里。
