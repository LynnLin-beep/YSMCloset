# 运维手册（M1）

适用版本：M1（Linux x64 已验收；Windows 11 x64 与 OCI 打包**未验证**，见 release-notes）。

## 1. 首次部署

```bash
# 1) 工具链（仅开发机需要；发行包含编译产物）
scripts/bootstrap-toolchain.sh

# 2) 编译
. scripts/env.sh
go build -o bin/ysmcloset ./cmd/ysmcloset
go build -o bin/ysmcloset-worker ./cmd/ysmcloset-worker

# 3) 初始化管理员（一次性口令，仅打印一次）
bin/ysmcloset user-init --data-dir /var/lib/ysmcloset --username admin

# 4) 启动（默认只监听 loopback）
bin/ysmcloset serve --addr 127.0.0.1:8080 --data-dir /var/lib/ysmcloset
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
| 诊断 | `bin/ysmcloset doctor` | 打印沙箱能力、数据库、迁移版本 |
| 备份 | `bin/ysmcloset backup --out /backup/ysmcloset-$(date +%F).db` | SQLite 在线一致性快照 |
| 恢复 | `bin/ysmcloset restore --in … --data-dir …` | 恢复后对账源目录并失效旧会话 |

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
| 扫描后无新模型 | `bin/ysmcloset doctor`；查看作业 `lastError` | 检查根目录权限、路径是否在禁用类型（SMB/NFS） |
| `CURSOR_STALE` 反复 | 策略或目录代次频繁变化 | 属预期；前端应重置游标重新查询 |
| 登录 429 | 限速触发 | 等待窗口或按运维流程放行；不要关闭限速 |
| 预览 404 | 能力为 `indexed` 或版本未发布 | 属预期（仅索引路径），不是故障 |
| 作业卡 running | 租约过期，或单条作业过重 | 队列会自动 `RequeueExpired`；确认 worker 未挂死。单作业上限默认 30m（`YSMCLOSET_JOB_TIMEOUT`），超时按 `quota` 失败且**不**自动重排——报错文案会点名上限，`bin/ysmcloset doctor` 的 `jobTimeout` 一栏是当前生效值 |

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
scripts/mariadb.sh initdb         # 建库 ysmcloset + 账号 ysmcloset/ysmcloset（幂等）
scripts/mariadb.sh dsn            # 打印 Go 用的 DSN
```

生产环境用自己的 MariaDB（10.11+）：

```sql
CREATE DATABASE ysmcloset CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'ysmcloset'@'%' IDENTIFIED BY '<强口令>';
GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, ALTER, INDEX, REFERENCES ON ysmcloset.* TO 'ysmcloset'@'%';
```

要点：

- **必须 `utf8mb4_bin`**：归一由应用层做（NFKC + casefold），数据库层不要再做大小写/重音折叠。
- 字符集在库级固定；客户端 DSN 也声明 `charset=utf8mb4&collation=utf8mb4_bin`。
- 迁移在服务启动时自动执行（`schema_migrations` 表），需要建表权限。
- 数据库连接串通过 `--db-dsn` 或 `YSMCLOSET_DB_DSN` 提供；**没有**隐式默认值。

## 8. 启动与健康检查

```bash
bin/ysmcloset serve --addr 127.0.0.1:8080 --data-dir /var/lib/ysmcloset \
  --db-dsn "$YSMCLOSET_DB_DSN"
curl -s localhost:8080/healthz          # 只返回最小状态
bin/ysmcloset doctor --db-dsn "$YSMCLOSET_DB_DSN"   # 沙箱能力、数据库连通性、表计数
```

- `--data-dir` 现在只保存**预览缓存**（IR/贴图），不再有数据库文件。
- 预览缓存可重建；数据库才是权威状态，**必须**纳入备份。

## 9. 备份与恢复

```bash
# 备份（一致性快照，不锁表）
bin/ysmcloset backup --db-dsn "$YSMCLOSET_DB_DSN" --out /backup/ysmcloset-$(date +%F).sql

# 恢复（先停服；恢复后重新对账源目录）
bin/ysmcloset restore --db-dsn "$YSMCLOSET_DB_DSN" --in /backup/ysmcloset-2026-11-20.sql
```

实现用 `mariadb-dump --single-transaction`（见 `cmd/ysmcloset/dbadmin.go`）：

- 需要 `mariadb-dump` 与 `mariadb` 客户端在 PATH，或用 `YSMCLOSET_MARIADB_DUMP` / `YSMCLOSET_MARIADB_CLIENT` 指定；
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
bin/ysmcloset serve --db-dsn "$YSMCLOSET_DB_DSN" --data-dir /var/lib/ysmcloset

# 备选：SQLite 单文件（小规模、离线、单机演示）
bin/ysmcloset serve --sqlite /var/lib/ysmcloset/ysmcloset.db --data-dir /var/lib/ysmcloset
```

规则（`cmd/ysmcloset/dbadmin.go: storageArgs`）：

- 显式 `--db-dsn` / `--sqlite` 优先于环境变量 `YSMCLOSET_DB_DSN` / `YSMCLOSET_SQLITE_PATH`；
- 两个显式参数**互斥**，同时给会直接报错；
- 都不给则报错，没有隐式默认值。

`ysmcloset doctor` 会打印 `dbBackend` 与 `dbVersion`，便于确认连的是哪个库。

## 12. 从旧 SQLite 库迁移到 MariaDB

```bash
# 1) 干跑：只统计源库行数
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db \
  --db-dsn "$YSMCLOSET_DB_DSN" --dry-run

# 2) 真跑（目标库必须为空；非空需 --force）
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN"

# 3) 如确需保留旧登录态（默认不迁移会话）
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" --include-sessions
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
bin/ysmcloset migrate-to-sqlite --to /var/lib/ysmcloset/rollback.db \
  --db-dsn "$YSMCLOSET_DB_DSN" --dry-run

# 2) 真跑（目标文件不存在会被创建并应用 SQLite 侧迁移；非空目标默认拒绝）
bin/ysmcloset migrate-to-sqlite --to /var/lib/ysmcloset/rollback.db --db-dsn "$YSMCLOSET_DB_DSN"

# 3) 确需保留登录态（默认不迁移会话）
bin/ysmcloset migrate-to-sqlite --to /var/lib/ysmcloset/rollback.db \
  --db-dsn "$YSMCLOSET_DB_DSN" --include-sessions

# 4) 启动在回滚库上
bin/ysmcloset serve --sqlite /var/lib/ysmcloset/rollback.db --data-dir /var/lib/ysmcloset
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
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" \
  --checkpoint /var/lib/ysmcloset/migrate-2026-11-20.json

# 中途 Ctrl-C / 断连 / 目标库重启后：带同一个检查点重跑即可
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" \
  --checkpoint /var/lib/ysmcloset/migrate-2026-11-20.json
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
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" \
  --since 2026-11-19T00:00:00Z --force
```

- 只对 append-only 表 `audit_events` 按 `at` 过滤；**其余表仍然全量重放**（幂等覆盖）；
- 审计事件的主键是不透明随机 ID（`aud_...`，128 位），按 `id` 幂等，所以边界上的重复行不会翻倍；
- **这不是 CDC**：源库里的 `UPDATE`/`DELETE` 不会被同步；`--since` 只是"把时间点之后新发生的
  审计事件补进去"。需要持续同步请等真正的复制/双写方案，别用这个跑常驻任务。

### 14.3 `--allow-unmapped`：源库有映射里没有的表/列

正向与反向迁移默认都会先比对源库的真实 schema：**非空的未知表、未知列会让迁移失败**，
并逐项列出名字。确认那些数据可以丢弃时才加 `--allow-unmapped`，此时会继续，但把丢掉的
内容写进报告（`Warnings`），CLI 会打印出来。

```bash
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" --dry-run
# 若报"源库里有未映射的数据"：先看清单，确认是新版本功能、本版本还没有映射
bin/ysmcloset migrate-from-sqlite --from /backup/ysmcloset.db --db-dsn "$YSMCLOSET_DB_DSN" --allow-unmapped
```

为什么默认失败：这条守卫是一次真实事故的产物——映射里曾经漏掉 `model_groups` 与
`models` 的 5 个组内列，迁移"成功"而版本组、版本号、备注、人工归组全部消失，逐表计数校验
看不出来（它只数映射里的表）。详见
[ADR 0011](../adr/0011-migration-data-completeness.md)。

物化组头（`is_group_head` / `group_version_count`）**不在**映射里，迁移后由目标侧重算；
若校验报"物化组头与现算不一致"，说明重算没收敛，迁移会失败而不是带着脏值放行。

### 14.4 已知限制（诚实清单）

| 限制 | 影响 | 规避 |
|---|---|---|
| 检查点粒度是表，不是行 | 中断时正在写的那张表要整天重放 | 表都不大；真遇到超大表可先单独迁该表 |
| 检查点续跑要求源库/目标库/`--since` 完全一致 | 换了目标库就不能续 | 换目标库请用新的检查点文件 |
| `--checkpoint` 会削弱原子性 | 失败后目标库是"部分表已提交" | 续跑到 `completed: true`，或重建目标库 |
| `--since` 只覆盖 `audit_events` | 其他表不能增量 | 其他表本来就小；全量重放是幂等的 |
| `--since` 不是 CDC | 源库的 UPDATE/DELETE 不同步 | 只把它当作"补新增审计"工具 |
| 反向迁移没有检查点 | 中断后要整库重跑 | 回滚是单事务，中断不留半套数据，重跑即可 |
| 迁移期间不保证在线 | 读取源库时服务仍在写会漏行 | 迁移窗口停写，或迁完再补一次 `--since` |
| 未映射的表/列默认让迁移失败 | 源库比映射新时要手动确认 | 看清清单后用 `--allow-unmapped`（会进报告） |
| 迁移 DDL 的"幂等"只按名字比 | 同名不同定义的列/索引不会被修正 | 迁移后跑 `ysmcloset doctor`，必要时手工核对 `information_schema` |
| 会话默认不迁 | 用户需重新登录 | `--include-sessions`（会恢复旧登录态，慎用） |

---

# 部署形态、升级与回滚（M4 追加）

完整步骤、验证状态与已知问题见 **`docs/operations/deployment.md`**（M4 新建）。
本节只放运维必须知道的结论与入口，避免两份文档各说一套。

## 15. 三种部署形态一览

| 形态 | 状态 | 物料 | 一句话 |
|---|---|---|---|
| 桌面发行包（tar.gz / zip） | Linux x64 **已验证**；Windows **未验证** | `scripts/build-release.sh` 产出 `dist/release/*` | 解包即用：`bin/ysmcloset` + `bin/ysmcloset-worker` + `web/` |
| systemd（无头 Linux） | **未验证**（本机无 systemd） | `packaging/systemd/ysmcloset.service` | 非特权账号、`ProtectSystem=strict`、只写数据目录 |
| OCI 容器 | **未验证**（本机无 docker） | `packaging/docker/{Dockerfile,compose.yaml,REVIEW.md}` | 多阶段构建，默认 distroless；容器内备份要用 `runtime-debian` target |

三种形态的共同前提没变：MariaDB 10.11+ 与 `YSMCLOSET_DB_DSN`、`--data-dir` 可写且不在 SMB/NFS、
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
ysmcloset doctor --json > /tmp/doctor-before.json
ysmcloset backup --out /backup/ysmcloset-pre-upgrade-$(date +%F).sql
ysmcloset version            # 记下来，回滚时要拿回同一个二进制

# 升级：替换 bin/ 与 web/，保留数据目录与配置；首次启动自动应用未执行的迁移
# 升级后：doctor 看 migrations 与计数，/healthz 探活

# 回滚：停止服务 → 恢复备份 → 启动旧二进制 → 对账源目录 → 失效旧会话
ysmcloset restore --in /backup/ysmcloset-pre-upgrade-2026-11-20.sql
```

三条不能忘：

1. **没有 down 迁移**：回滚 = 恢复备份（`ysmcloset restore` 会自动另存恢复前现场）。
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
| 3 | Windows 同目录找不到 worker（`workerPath()` 不补 `.exe`） | Windows 上预览会失败 | 未修；发行说明要求设 `YSMCLOSET_WORKER_PATH` |
| 4 | 迁移无 down（可建表/加索引/补列） | 回退只能靠备份恢复 | 未修，文档与演练均已写明 |
| 5 | distroless 镜像无 `mariadb-dump` | 容器内 `ysmcloset backup` 失败 | 已提供 `runtime-debian` target |
| 6 | `.dockerignore` 只在上下文根生效 | 不排除会把 4.2 GB `.toolchain/` 送进构建上下文 | 已在 REVIEW.md 与 deployment.md 写明用法 |
| 7 | `pnpm -C web build` 在干净检出上会因 `ERR_PNPM_IGNORED_BUILDS` 失败 | 发布脚本/镜像构建中断 | `build-release.sh` 自动回退到显式 `tsc`+`vite`；Dockerfile 用显式调用 |
| 8 | `ysmcloset migrate-to-sqlite` 有实现但没在 `cmd/ysmcloset/main.go` 分派 | 后端回退路径不可用（`未知子命令`，退出码 2） | 未修，见 deployment.md §7 |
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
bin/ysmcloset tags-sync --db-dsn "$YSMCLOSET_DB_DSN" --data-dir /var/lib/ysmcloset --root /srv/models

# 确认无误后应用
bin/ysmcloset tags-sync --db-dsn "$YSMCLOSET_DB_DSN" --data-dir /var/lib/ysmcloset --root /srv/models --apply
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

---

# 版本组与原包下载（ADR 0003，2026-11-21 追加）

## 20. 怎么看一个模型有哪些版本

三个入口，口径一致（同一套可见性与排序规则）：

| 入口 | 位置 | 说明 |
|---|---|---|
| 列表（默认） | `GET /api/v1/models` | **每组一条**（代表版本）。`versionCount` = 该组当前主体可见的版本数 |
| 列表（逐版本） | `GET /api/v1/models?grouped=false` | 每条模型一行，`versionCount` 恒为 1（兼容开关，给老客户端与排障用） |
| 版本清单 | `GET /api/v1/models/{id}/versions` | 该模型所在组内**当前主体可见**的版本，按版本号降序 |
| CLI | `ysmcloset groups list [--json]` | 组 id / 标题 / 成员数 / 各成员版本号（降序） |

- 「代表版本」= 组内版本号最大的那条（`version_sort` 降序，同号取 `updated_at` 最新，再同则 `id` 最小）。
- 版本号排序是**数值键**（`1.10` 在 `1.9` 之后），不是字符串比较；没有版本词元的模型 `versionLabel` 为空串，CLI 显示「未标版本」。
- **编辑备注会更新 `updated_at`**：`updated_at` 参与列表排序，因此改备注可能改变列表排序，
  并在 `version_sort` 平局时翻转代表版本（代表版本同号时取 `updated_at` 最新）。需要稳定排序时以版本号为准。
- **库里没有任何 `group_id` 非空的行**时，默认模式与 `grouped=false` 的返回**逐字段相同**
  （每行自成一组、`versionCount` 恒 1），而且不会为收敛付出代价。
  注意：扫描/导入会为**任何带版本词元的模型**建组（单版本也会得到 size=1 的组），
  所以回填不是进入快路径的前置条件——决定快路径的是"有没有组"，不是"回填跑没跑"。
  "升级后列表条数没变"仍然是预期现象（单版本组也是一组一行）；用 `ysmcloset groups list`
  确认组是否已建立。
- 逐版本模式与默认模式的游标**互不通用**：切换模式后旧游标一律 `CURSOR_STALE`，需要重新拉第一页（这是有意的：否则会静默返回错页）。

实测（临时库：2,000 模型、1,000 个组、每组 2 个版本）：

```text
$ ysmcloset groups list --db-dsn "$CLI_DSN"
组 id       标题           成员数  版本（降序）
mg-000001  初音未来 000001  2    2.0 [model-0000001] · 1.0 [model-0000000]
mg-000003  初音未来 000003  2    2.0 [model-0000005] · 1.0 [model-0000004]
mg-000004  初音未来 000004  2    2.0 [model-0000007] · 1.0 [model-0000006]
mg-000005  初音未来 000005  2    2.0 [model-0000009] · 1.0 [model-0000008]
...
共 1000 个组，成员合计 2000 条（每行一次模型版本；标题带「（人工）」表示 manual=1，改名后自动分组不再覆盖它）
```

`--json` 输出与 HTTP 的 `GET /api/v1/admin/model-groups` 同字段（`id/groupKey/title/manual/memberCount`），另加 `members[]`：

```json
[
  {
    "id": "mg-000003",
    "groupKey": "gk-000003",
    "title": "初音未来 000003",
    "manual": false,
    "memberCount": 2,
    "members": [
      { "modelId": "model-0000005", "displayName": "Hatsune 初音ミク 0005", "versionLabel": "2.0", "versionSort": 2 },
      { "modelId": "model-0000004", "displayName": "Neko 初音ミク 0004", "versionLabel": "1.0", "versionSort": 1 }
    ]
  }
]
```

## 21. 人工拆并：`ysmcloset groups merge|split|rename`

三条命令与 HTTP 端点**是同一套用例**（`MergeGroup/SplitGroup/RenameGroup`），校验顺序、
`group_locked`、审计、目录代次递增完全一致，改哪边都不会出现两套规则：

| CLI | HTTP | 作用 |
|---|---|---|
| `ysmcloset groups merge <groupId> <modelId>...` | `POST /api/v1/admin/model-groups/{id}/members` | 把模型并入组 |
| `ysmcloset groups split <groupId> <modelId>...` | `POST /api/v1/admin/model-groups/{id}/split` | 把组内模型拆到一个新组 |
| `ysmcloset groups rename <groupId> "新标题"` | `PATCH /api/v1/admin/model-groups/{id}` | 改组标题 |

必须知道的语义：

- **人工并入/拆出一律写 `group_locked=1`**：此后自动分组（扫描/导入）不再改动这些行的归属。
  本版没有"交回自动分组"的命令，要撤销只能由管理员在库里把 `group_locked` 放回 0 后重新对账。
- `split` 建的新组：标题 = 原标题 + `（拆分）`，组键带随机后缀（多次拆分各得新组，不会被合回同一个组）。
- 把一个组的成员**全部**拆走后，原组会留下 0 个成员：它**不会**再出现在 `ysmcloset groups list` 与管理端组列表里（列表只返回至少有一个成员的组），但**行仍在库里**（本版没有"删除组"的命令，按组 id 用 `Get` 仍能取到、`memberCount=0`）。
- `rename` 成功后 `manual=1`：自动分组不再覆盖标题。
- 并入后同组出现**相同且非空**的 `version_label` → 拒绝，且不写入：
  - 与**可见**成员重复 → HTTP 409 `DUPLICATE_VERSION`（CLI 提示"先改版本号再并"）；
  - 只与**不可见**成员重复 → HTTP 409 `CONFLICT`（通用码：不告诉你冲突的是哪个版本号，
    否则可以用并入动作试探隐藏成员的版本号）。
  空版本号不参与该判定：同一组里多个"未标版本"是正常形态。
- **身份**：CLI 用库里的真实管理员账户（默认第一个启用中的 admin，`--as <用户名>` 指定），
  审计 `actor_user_id` 与 HTTP 同源；受限标签的可见性按该账户的实际组成员判定
  （管理员**不**因此获得受限资产读取权）。库里没有管理员时命令直接报错——先 `ysmcloset user-init`。

实测（同一临时库）：

```text
$ ysmcloset groups rename mg-000001 "初音未来 全年龄版" --db-dsn "$CLI_DSN"
已改组 mg-000001 的标题为 "初音未来 全年龄版"（manual=1，自动分组不再覆盖）

$ ysmcloset groups split mg-000001 model-0000000 --db-dsn "$CLI_DSN"
已从 mg-000001 拆出 1 个模型到新组（标题为原标题 + 「（拆分）」；用 ysmcloset groups list 查新组 id）

$ ysmcloset groups list --db-dsn "$CLI_DSN" | grep -E "全年龄版|共 "
mg-000001                            初音未来 全年龄版（人工）  1    2.0 [model-0000001]
mg_bc70cdf7c95a6909680a21b965fe6e6f  初音未来 全年龄版（拆分）  1    1.0 [model-0000000]
共 1001 个组，成员合计 2000 条（…）

$ ysmcloset groups merge mg-000002 model-0000004 --db-dsn "$CLI_DSN"   # 该组已有 1.0
ysmcloset groups: 并入后同一组会出现重复版本号（先改版本号再并）: conflict: duplicate version label
exit=1

$ ysmcloset groups merge mg-000002 model-0000000 --db-dsn "$CLI_DSN"   # 版本号改成 3.0 后再并
已并入 mg-000002：1 个模型（归属已锁定，自动分组不再改动）
mg-000002                            镜音铃 全年龄        3    3.0 [model-0000000] · 2.0 [model-0000003] · 1.0 [model-0000002]
```

审计（与 HTTP 同一张表，`detail` 形状 `group=<id> models=<n> [split=<新组>|title=<标题>]`）：

```text
actor_user_id                    action        object_id  detail
usr_fyk25nr65egos43ygnkt56mf2i   group.merge   mg-000002  group=mg-000002 models=1
usr_fyk25nr65egos43ygnkt56mf2i   group.split   mg-000001  group=mg-000001 models=1 split=mg_bc70cdf7c95a6909680a21b965fe6e6f
usr_fyk25nr65egos43ygnkt56mf2i   group.rename  mg-000001  group=mg-000001 models=2 title=初音未来 全年龄版
```

## 22. 升级：用 `ysmcloset backfill-groups` 回填历史模型

引入版本组之前入库的模型没有 `group_id/version_label/version_sort`。回填把它们补齐：

```bash
# 0) 先备份（回填只写派生列，但"能回滚"比"应该没问题"重要）
bin/ysmcloset backup --out /backup/ysmcloset-$(date +%F).sql

# 1) 预演：只统计，不写库
bin/ysmcloset backfill-groups --dry-run

# 2) 真跑（幂等，可重复执行）
bin/ysmcloset backfill-groups

# 3) 复核：看组与成员版本号是否符合预期
bin/ysmcloset groups list | head
```

- **它不在启动时自动跑**（早期任务书里"启动时也会自动跑一次"的说法不成立）：
  对无版本号的模型，`group_id IS NULL AND group_locked = 0` 永远成立，自动回填会让每次启动
  都全表重写且永远收敛不了。回填因此是一次**显式运维动作**。
- 幂等：可重复执行；中途中断（Ctrl-C / 断连 / 库重启）后直接重跑，未提交的批次已回滚。
- 只在**没有版本词元**的模型上留下 `skipped`：它们本就不该入组，所以每次运行都会看到这个数字。
- `--batch N`：一个事务写多少条来源（默认 500）。`--limit N`：本次最多处理多少个模型，
  **每次运行都从最小来源 ID 重新开始**，不会续跑到表尾——它用于"先看前 N 条的效果"。
- `--json` 给脚本用（`dryRun/scanned/assigned/detached/groups/skipped/failed/durationMs/interrupted`）。
  命令**跑起来之后**，无论成功还是中断，结果 JSON 都只出现在 stdout（一条文档、没有中文前缀行；
  中断只体现在 `interrupted: true`），所以 `bin/ysmcloset backfill-groups --json >stats.json 2>err.log`
  （或 `--json 2>/dev/null >stats.json`）这条管道成立，`jq` 只需读 stdout。
  但 stderr 不是"只有一行错误"那么干净：它是**诊断流**，除 main 的错误行
  （`ysmcloset backfill-groups: <err>`）外，`slog` 的 warning（组键推导失败、单个模型分组失败）也会落在这里。
  另有**跑之前**就失败的路径（`--batch/--limit` 取值不合法、DSN/存储装配失败）：那种情况**没有** JSON，
  只有 stderr 的错误行。脚本要按"先看退出码 → 再看 `interrupted`/`failed` → 最后才解析 stdout"的顺序判断，
  不要假设"stdout 一定有 JSON"或"stderr 只有一行"。
  非 `--json` 时人读统计落 stdout（中断时标题为「回填统计（部分）」）、中断说明落 stderr。
  有模型分组失败（`failed > 0`）时退出码非零：定时脚本不要把它当成功。
- **回填后请重拉第一页**：回填只写派生列（`group_id/version_label/version_sort`），
  **不递增目录代次**，所以旧游标不会 `CURSOR_STALE` —— 但列表的"代表版本"已经变了，
  继续用旧游标翻页会漏行或重复（游标里存的是上一页最后一行的 `updated_at`+`id`）。
  客户端与脚本在回填后重新从第一页取，不要复用回填前的游标。
- 回填后仍建议人工看一眼 `ysmcloset groups list`：自动分组只保证"同名同组"，把不该合并的合成一组
  要用 `ysmcloset groups split` 拆开（见 §21）。

## 23. 原包下载：两个开关、临时磁盘与 HEAD 的代价

**默认关闭**。要下载原包，必须同时满足两道开关：

| 开关 | 位置 | 默认 | 打开方式 |
|---|---|---|---|
| 全局总开关 | 环境变量 `YSMCLOSET_ALLOW_PACKAGE_DOWNLOAD` | 关 | 启动服务时设为 `1`/`true`/`yes`/`on` |
| 单根收紧 | `roots.download_enabled` | `true`（不额外限制） | `PATCH /api/v1/admin/roots/{id}` body `{"downloadEnabled": true}`（写审计 `root.download_enabled`） |

守卫顺序（`OpenPackage`，全部在开始写响应体之前完成，所以错误码是可信的）：

1. 不可见 / 不存在 → **404**（不泄露存在性）；
2. 未发布或来源非 active → **404**（与"不存在/不可见"同形）。可见性谓词本身已经
   包含 `m.state='published' AND s.status='active'`，所以这类版本在 HTTP 上根本
   "不存在"；`409 SOURCE_UNAVAILABLE` 只存在于用例层契约（`OpenPackage` 的哨兵），
   真实适配器上不可达。客户端错误码不承载"为什么不可用"——需要运维动作时，靠
   扫描/作业日志（来源状态迁移）与审计（审核/发布动作）定位，不要靠 404 之外的状态码。
3. 全局开关关闭 → **403** `DOWNLOAD_DISABLED`；
4. 根已停用、或该根 `downloadEnabled=false` → **403** `DOWNLOAD_DISABLED`（同码同状态：语义是"这里不提供下载"）；
5. 路径守卫（`os.OpenRoot`，拒绝 `..`／绝对路径／指向根外的符号链接；额外拒绝 Windows 非法名与保留名）；
6. 大小与条目上限 → **413**（包过大 / 条目过多，两种文案分开）。

上限：`YSMCLOSET_PACKAGE_MAX_BYTES`（默认 512 MiB，按"净内容 + 每条目约 200B 头开销"估算，打包过程中复查）；
条目数硬上限 10,000（常量，不是配置项——它是资源保护，改它要改代码）。

### 磁盘与并发的硬约束

- 每**一个**下载请求都会在 `<data-dir>/tmp` 落一份**完整 zip**（目录型来源现场打包），读完或客户端断开即删。
- **没有并发配额**：N 个并发下载 = N 份临时 zip 同时在盘上。运维约束（代码里不做隐式限流）：
  - `<data-dir>` 可用空间 ≥ 单个最大包体积 × 预期最大并发数（留余量）；
  - 并发下载数由反代/前置限流控制，不要直接对公网开放 `/api/v1/models/{id}/package`；
  - 清理兜底：进程崩溃可能留下 `pkg-*.zip`，可按前缀手工清理（`<data-dir>/tmp/pkg-*`）。
- 前端详情页用 fetch + blob 取件（为了区分离散的 403），**整包进内存**；数百 MiB 的包请用
  `curl -OJ` 或浏览器直连 URL，不要点详情页按钮。

### HEAD 也会完整打包（已知代价）

`GET /api/v1/models/{id}/package` 在 Go 1.22+ 的路由里同时匹配 HEAD，因此 **HEAD 请求会走到同一套
守卫与打包逻辑**（大目录可能是数十秒 CPU + 一份临时 zip），只是响应体被丢弃、且**不写**
`model.package_download` 审计（`app.WithPackageProbe`）。

因此：

- 探活用 `GET /healthz`，不要用下载端点；
- "这个版本能不能下"不要在探测面反复试——命中 403 才说明关着；
- 下载审计记的是"有人取走了包"，成功取件才有 `model.package_download` 一条。

### 下载相关的限制（本版未解决）

- 详情页的下载按钮**不做能力预判**：开关关着时按钮仍会出现，点下去拿到 403 后隐藏，**刷新后会重新出现**。
- 非 ASCII 文件名（`Content-Disposition` 的 `filename*=UTF-8''…`）在 headless 浏览器下**未验证**。
- 包内文件名含 Windows 非法字符/保留名（如 `CON`、`a:b`）时**整包拒绝**：扫描器可能登记成功而下载被拒，
  这是有意的单向差异（下载侧要产出跨平台可解压的 zip）。
