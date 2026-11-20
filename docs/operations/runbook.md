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
