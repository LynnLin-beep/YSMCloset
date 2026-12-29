# YSMCloset（ysmcloset）

本地模型库管理器：扫描管理员配置的根目录，索引 `.ysm` / 明文目录 / ZIP，
做标签、审核与权限控制，并在浏览器里预览模型（几何、骨骼、贴图、轮盘动画）。
它不是 Minecraft 模组，不需要安装游戏、Java 或 X11。

- 设计：`docs/superpowers/specs/2026-11-18-ysmcloset-design.md`
- 存储：MariaDB（默认）或 SQLite（备选）——见 `docs/adr/0001-storage-mariadb.md`
- 发布状态与已知限制：`docs/operations/release-notes.md`

## 快速开始（本机，无需 root）

```bash
# 1) 工具链（Go 1.26.11，落在 .toolchain/，不碰系统目录）
scripts/bootstrap-toolchain.sh
. scripts/env.sh

# 2) 数据库（MariaDB 10.11，Debian 包解压方案，约 15MB）
scripts/bootstrap-mariadb.sh
scripts/mariadb.sh start
scripts/mariadb.sh initdb
export YSMCLOSET_DB_DSN="$(scripts/mariadb.sh dsn)"

# 3) 构建并启动
go build -o bin/ysmcloset ./cmd/ysmcloset
go build -o bin/ysmcloset-worker ./cmd/ysmcloset-worker
bin/ysmcloset user-init --username admin            # 打印一次性口令
bin/ysmcloset serve --addr 127.0.0.1:8080
```

打开 `http://127.0.0.1:8080`（前端需先构建：`pnpm -C web build`）。
首次使用：管理员 → 根目录 → 新建（勾选「可信」才允许解码预览）→ 扫描 → 审核批准。

**不想用 MariaDB？** 用 SQLite 备选后端：

```bash
bin/ysmcloset serve --sqlite .data/ysmcloset.db --data-dir .data
```

## CLI

| 命令 | 用途 |
|---|---|
| `ysmcloset serve` | 启动 Web 服务（同源 API + 前端 + 作业循环） |
| `ysmcloset scan --root <路径>` | 对已登记的根目录立即对账一次 |
| `ysmcloset doctor` | 沙箱能力、数据库连通性、表计数、解码开关 |
| `ysmcloset backup --out x.sql` | 一致性逻辑备份（MariaDB）或 `VACUUM INTO`（SQLite） |
| `ysmcloset restore --in x.sql` | 恢复（默认先备份现场） |
| `ysmcloset user-init` | 创建初始管理员（一次性口令） |
| `ysmcloset tags-sync --root <路径> [--apply]` | 文件名 ↔ 自定义标签同步（默认预演；会重命名源文件，需先开启该根） |
| `ysmcloset groups <list\|merge\|split\|rename>` | 模型版本组：列出各组与成员版本号、人工拆/并、改标题（与 `/admin/model-groups` 同一用例） |
| `ysmcloset backfill-groups [--dry-run] [--batch N] [--limit N]` | 给引入版本组之前入库的模型回填组归属（幂等，可重复执行） |


所有命令都需要存储后端：`--db-dsn` / `YSMCLOSET_DB_DSN`，或 `--sqlite` / `YSMCLOSET_SQLITE_PATH`。

## 结构

```
cmd/ysmcloset            服务入口（serve/scan/doctor/backup/restore/user-init/migrate）
cmd/ysmcloset-worker     解析 worker（不监听网络，stdin/stdout JSON）
internal/app       用例层与端口（Store/Tx/Service；冻结契约）
internal/domain    领域类型与哨兵错误
internal/persistence/{mariadb,sqlite}  两个存储适配器（实同一组端口）
internal/policy    可见集与单条判定（唯一授权口径）
internal/search    归一、词法、游标
internal/catalog   目录用例（Patch/Review/BulkTag）
internal/scanner   对账（安全遍历、摘要）
internal/jobs      持久队列（租约、重试）
internal/formats   容器探测、解码、worker 协议
internal/preview   ModelIR 校验与原子发布
internal/httpapi   REST/SSE、中间件、DTO、错误映射
web/               React + Three.js 查看器
tests/{acceptance,parity,migration}   端到端 / 跨后端等价 / 迁移
```

依赖方向：`httpapi → app → {catalog,policy,search,jobs,preview,scanner}`；
适配器实现在最外层；`internal/wire` 是唯一组装点。

## 测试与验证

```bash
. scripts/env.sh
. scripts/ci-local-mariadb.sh      # 起库并导出 YSMCLOSET_DB_DSN / YSMCLOSET_DB_ADMIN_DSN
go test ./... -count=1             # 全部（需要 MariaDB）
scripts/ci.sh                      # 等价 CI：gofmt/vet/交叉编译/测试/web/浏览器/契约对齐
```

- **浏览器真机验收**：`scripts/install-chrome.sh`（一次性装 chrome-headless-shell）
  之后 `scripts/verify-webgl.sh` 会用真实 WebGL2 渲染一份后端产出的 IR，
  断言非背景像素、动画驱动、无加载警告，并落截图到 `docs/evidence/`。
- **性能基线**：`scripts/perf-baseline.sh`（50k 模型 / 250k 标签关联，见
  `docs/compat/perf-baseline.md`）。
- **升级与回滚演练**：`scripts/upgrade-rollback-drill.sh`（真跨版本迁移 + 备份恢复）。
- 本机没有 gcc，`-race` 只能在 CI 主机跑（`scripts/ci.sh` 会探测并退化）。

## 已知边界（详见 release notes）

- 不可信输入**不解码**：本机无法创建 user namespace，未标记「可信」的根只做索引；
  可信根解码会带 `TRUSTED_DECODE_WITHOUT_SANDBOX` 诊断。
- `.ysm` 只做头部探测与分桶，**不解码**；真实 `.ysm` 资产是 `no fixture`。
- 控制器 / MoLang / 音频不支持，口径见 `docs/compat/preview-subsets.md`。
- Windows / OCI / arm64 只做过交叉编译，未运行验收。
