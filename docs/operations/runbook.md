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
