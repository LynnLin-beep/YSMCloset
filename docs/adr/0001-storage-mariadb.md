# ADR 0001：存储后端从 SQLite 迁移到 MariaDB

- 状态：已采纳（用户要求）
- 日期：2026-11-20
- 影响范围：`internal/persistence/**`、`internal/wire`、`cmd/ysmcloset`、`scripts/**`、部署与备份口径
- 取代：设计稿 §2「SQLite（候选 modernc.org/sqlite）」与 §4.1 FTS5 检索方案

## 背景

原设计（`docs/superpowers/specs/2026-11-18-ysmcloset-design.md`）选择 SQLite：单文件、
零运维、WAL 单写者足够支撑单实例。用户明确要求「YSM 的存储管理使用 MariaDB」，这是产品级约束，
不是性能优化——意味着**部署形态、检索实现、备份方式、并发模型**都要相应改变。

## 决策

1. 存储后端改为 **MariaDB 10.11（InnoDB）**，通过 `github.com/go-sql-driver/mysql`（纯 Go）访问。
2. 新增适配器包 `internal/persistence/mariadb`，实现与 SQLite 版**同一组** `app.Store` / `app.Tx` /
   `app.BindingRepo` 端口；`internal/app`、`internal/domain` 与 HTTP 契约不变。
3. 检索由 FTS5 改为**词元表** `model_terms`：
   - 归一仍走 `internal/textnorm`（NFKC → casefold → 空白折叠）；
   - ASCII/拉丁/数字词入表为整词，查询用 `term LIKE 'word%'`（保留设计稿的「词前缀」语义）；
   - CJK 切成二元组入表，查询要求每个二元组都存在（等价于原「字面包含」分支）。
   - **不使用** MariaDB 的 InnoDB FULLTEXT：它不支持 MySQL 的 `WITH PARSER ngram`，
     默认分词器不切分中文，无法满足设计稿的 CJK 查询要求。
4. 作业去重改用「生成列 + 唯一索引」替代 SQLite 的部分唯一索引：
   `dedupe_active = IF(state IN ('queued','running') AND dedupe_key<>'', dedupe_key, NULL)`，`UNIQUE(dedupe_active)`。
5. 长文本唯一约束改用 `SHA2` 生成列（`path_hash` / `rel_path_hash`），避免 InnoDB 索引长度上限。
6. 备份/恢复从 `VACUUM INTO` 改为 `mariadb-dump --single-transaction` / 客户端导入。
7. 部署前提：需要可用的 MariaDB 实例与账号；`YSMCLOSET_DB_DSN`（或 `--db-dsn`）为必需配置，
   不再存在「单文件即全部状态」的部署方式。

## 后果

### 变好的
- 真正的多写者并发：不再有「单连接串行化」约束，`WithTx` 的事务隔离交给 InnoDB（RR）。
- 可在多实例/多机复用的标准运维路径（dump、监控、复制）纳入既有体系。
- 词元表让检索语义**可被测试精确断言**（ASCII 前缀 + CJK 二元组），不依赖服务端分词配置。

### 变差的 / 新增成本
- **运维面变大**：需要数据库实例、账号、备份策略、磁盘容量规划；`docs/operations/runbook.md` 相应改写。
- **测试必须连真实数据库**：不再能"临时文件即测"。CI 与本地都要拉起 MariaDB（见 `scripts/mariadb.sh`）。
- **迁移风险**：SQLite 与 MariaDB 的 DDL/约束表达不同，词元索引需要回填（`ReindexAll` 类工具）。
- **不再有 WAL 语义**：一致性依赖 InnoDB 事务与 `--single-transaction` 备份。

## 备选方案与放弃原因

| 方案 | 放弃原因 |
|---|---|
| 继续 SQLite，仅"看起来满足" | 与用户明确要求冲突 |
| MariaDB + InnoDB FULLTEXT（ngram/mroonga） | 本机无 mroonga；MariaDB InnoDB 全文不支持 `WITH PARSER ngram`，CJK 无法切分 |
| MariaDB + 外部搜索引擎（Meilisearch/ES） | 首版运维面过大，且可见性过滤必须在同一事务内完成，外置索引难以保证不越权 |
| 双后端长期并存 | 两套 SQL 与两套测试长期漂移，属于重复所有者 |

## 迁移路径

1. `scripts/bootstrap-mariadb.sh` + `scripts/mariadb.sh` 提供本机可复现实例（无需 root）。
2. `internal/persistence/mariadb` 与 SQLite 版**语义对等**，用跨适配器一致性测试锁定（同数据、同查询、同结果集）。
3. `internal/wire` 切换到 MariaDB；SQLite 适配器保留一个版本周期并标注弃用，之后删除（需另行确认）。
4. 旧 SQLite 数据迁移工具（表→表 + 词元回填）放在 `cmd/ysmcloset migrate-from-sqlite`（后续里程碑，未在本 ADR 一次性完成）。

## 补充决定（2026-11-20，用户确认）

1. **SQLite 保留为可配置的备选后端**，不是"待删除的遗留代码"：
   `wire.Options` 同时接受 `DSN`（MariaDB，默认）与 `SQLitePath`（备选），
   选择规则集中在 `wire.openStore`：
   - 显式 `--db-dsn` / `--sqlite` 优先于环境变量；
   - 两个显式参数互斥（同时给是配置错误，不做"悄悄选一个"）；
   - 都没有则报错，不做隐式默认。
   用途：单文件部署、离线环境、以及 `tests/parity` 的参照实现。

2. **提供 `ysmcloset migrate-from-sqlite`**（`internal/migrate`）：
   - 显式列映射（`groups`→`user_groups`、`settings.key`→`setting_key`）；
   - 迁移中用 `SET FOREIGN_KEY_CHECKS=0` 处理 `models ↔ model_revisions` 的互相引用，
     提交后用孤儿检查证明完整性；
   - 迁移后 `ReindexAll` 回填 `model_terms`（词元是新概念，不搬就没有检索）；
   - **默认不迁移会话**（避免旧实例的登录态继续有效），`--include-sessions` 可显式开启；
   - 校验：逐表计数 + 孤儿检查 + 模型词元齐备，任一不符即失败；
   - `--dry-run` 只统计，`--force` 才允许写非空目标。

3. 两套 SQL 的长期漂移风险由 `tests/parity`（同数据同操作、快照全等）与
   `TestScenarioHasExpectedSemantics`（独立期望值）共同兜住。
