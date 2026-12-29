# YSMCloset

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26.11-00ADD8?logo=go&logoColor=white)](go.mod)
[![Frontend](https://img.shields.io/badge/Web-React%20%2B%20Three.js-61DAFB?logo=react&logoColor=black)](web/)

**YSMCloset** 是一个面向本地自托管的 Minecraft YSM 模型库管理器：扫描管理员配置的根目录，索引 `.ysm` / 明文目录 / ZIP 包，提供标签、版本组、审核与权限控制，并在浏览器内通过 WebGL2 实时预览模型（几何、骨骼、贴图、轮盘动画）。同时内置 OpenAI 兼容多模态 AI 分类器与 MCP stdio 服务。

它不是 Minecraft 模组，不需要安装游戏、Java 或 X11。

---

## 核心特性

- **安全索引与对账**：只读扫描管理员登记的模型根目录，支持内容摘要去重、版本组（`groups`）归并/拆分、文件名 ↔ 标签双向同步（`tags-sync`）。
- **浏览器 3D 预览**：React + Three.js（WebGL2）渲染几何、骨骼层级、贴图与轮盘动画，支持 WebGL 上下文丢失自动恢复。
- **权限与审核工作流**：用户组 ACL、策略版本并发控制（`If-Match` / `rowVersion`）、受限标签分级、审阅与审计日志。
- **内置 AI 模型分类器**：兼容任意 OpenAI `/v1/chat/completions` 接口（OpenAI、Gemini、DeepSeek、Ollama、vLLM 等），支持多模态贴图视觉分类（`YSMCLOSET_AI_VISION`）与 Web UI 一键 AI 分类。
- **MCP 服务集成**：`ysmcloset mcp` 提供标准 stdio JSON-RPC 2.0 MCP 服务，方便 AI 助手直接检索和管理模型库。
- **双存储后端**：默认 **MariaDB 10.11**（推荐生产/并发），同时支持 **SQLite** 单文件免运维运行（`modernc.org/sqlite`，纯 Go 零 CGO）。

---

## Docker 部署（推荐）

仓库根目录已内置 `.dockerignore`，Docker 构建与 Compose 文件位于 `packaging/docker/`。

### 1. Docker Compose 一键启动（YSMCloset + MariaDB 10.11）

```bash
# 1) 准备环境变量（将密码替换为强密码）
cp packaging/docker/.env.example packaging/docker/.env
# 编辑 packaging/docker/.env，至少修改：
#   YSMCLOSET_DB_ROOT_PASSWORD=...
#   YSMCLOSET_DB_PASSWORD=...
#   YSMCLOSET_MODELS_DIR=/your/models/dir   # 只读挂载到容器 /models

# 2) 构建并启动服务
docker compose --env-file packaging/docker/.env -f packaging/docker/compose.yaml up -d --build

# 3) 检查健康状态
curl -sS http://127.0.0.1:8080/healthz
curl -sS http://127.0.0.1:8080/readyz

# 4) 初始化管理员账号（打印一次性口令）
docker compose --env-file packaging/docker/.env -f packaging/docker/compose.yaml \
  run --rm --no-deps ysmcloset \
  user-init --data-dir /var/lib/ysmcloset --username admin
```

启动后访问 `http://127.0.0.1:8080`。首次使用建议按以下顺序配置：
**管理员 → 根目录 → 新建（勾选「可信」后才允许解码预览）→ 扫描 → 审核批准**。

> **安全说明**：`compose.yaml` 默认仅将服务端口绑定到 `127.0.0.1:8080`，且不对外暴露 MariaDB 3306；容器启用只读根文件系统（`read_only: true`）、`cap_drop: [ALL]`、`no-new-privileges:true`，模型目录以 `:ro` 只读挂载。公网访问请置于 HTTPS 反向代理后，并配置 `YSMCLOSET_ALLOWED_ORIGINS`。

### 2. 两种镜像构建目标

`packaging/docker/Dockerfile` 提供两个运行目标（均为 `CGO_ENABLED=0` 静态构建，且 `ysmcloset` 与 `ysmcloset-worker` 均安装在 `/usr/local/bin/` 同目录）：

| 构建目标 | 基础镜像 | 特点与适用场景 |
|---|---|---|
| `runtime`（默认） | `gcr.io/distroless/static-debian12:nonroot` | 最小攻击面，无 shell；健康检查使用 `ysmcloset doctor --json`（仅验证数据库连通）。**不含** `mariadb-dump`，容器内无法直接运行 `backup`/`restore`。 |
| `runtime-debian` | `debian:bookworm-slim` | 含 `mariadb-client`、`curl`、`tini`（自动回收子进程）；健康检查探测 `http://127.0.0.1:8080/readyz`；支持在容器内直接执行 `ysmcloset backup` / `restore`。 |

单独构建命令：

```bash
# 默认 distroless 镜像
docker build -f packaging/docker/Dockerfile -t ysmcloset:dev .

# 带 MariaDB 客户端与 /readyz 健康检查的 debian-slim 镜像
docker build -f packaging/docker/Dockerfile --target runtime-debian -t ysmcloset:dev-debian .
```

> **提示**：两个目标镜像的运行 UID 不同（`runtime`: `65532`，`runtime-debian`: `10001`），不要交叉挂载同一个 `ysmcloset-data` 卷，如需切换请先调整数据目录属主。

### 3. 在容器内启用 AI 分类 / 访问宿主机 Ollama

在 `packaging/docker/.env` 中配置即可，`compose.yaml` 已预置 `extra_hosts: ["host.docker.internal:host-gateway"]`：

```bash
# 方式 A：宿主机 Ollama / vLLM
YSMCLOSET_AI_BASE_URL=http://host.docker.internal:11434/v1
YSMCLOSET_AI_MODEL=qwen2.5:14b
YSMCLOSET_AI_API_KEY=

# 方式 B：云端 OpenAI 兼容接口（OpenAI / DeepSeek / Gemini）
YSMCLOSET_AI_BASE_URL=https://api.openai.com/v1
YSMCLOSET_AI_API_KEY=sk-xxx
YSMCLOSET_AI_MODEL=gpt-4o-mini

# 可选：开启多模态贴图视觉分类（需模型支持 Vision）
YSMCLOSET_AI_VISION=true
```

---

## 本机快速开始（无需 Docker / root）

```bash
# 1) 安装自包含工具链（Go 1.26.11，落在 .toolchain/，不碰系统目录）
scripts/bootstrap-toolchain.sh
. scripts/env.sh

# 2) 构建前端与后端
pnpm -C web build
go build -o bin/ysmcloset ./cmd/ysmcloset
go build -o bin/ysmcloset-worker ./cmd/ysmcloset-worker
```

### 使用 SQLite（单文件，零外部依赖）

```bash
bin/ysmcloset user-init --sqlite .data/ysmcloset.db --data-dir .data --username admin
bin/ysmcloset serve --sqlite .data/ysmcloset.db --data-dir .data --addr 127.0.0.1:8080
```

### 使用 MariaDB 10.11（推荐生产与多并发）

```bash
scripts/bootstrap-mariadb.sh
scripts/mariadb.sh start
scripts/mariadb.sh initdb
export YSMCLOSET_DB_DSN="$(scripts/mariadb.sh dsn)"

bin/ysmcloset user-init --username admin
bin/ysmcloset serve --addr 127.0.0.1:8080
```

---

## 环境变量

所有命令均通过 `--db-dsn` / `YSMCLOSET_DB_DSN` 或 `--sqlite` / `YSMCLOSET_SQLITE_PATH` 指定存储后端。

| 变量名 | 说明 | 默认值 |
|---|---|---|
| `YSMCLOSET_DB_DSN` | MariaDB DSN（推荐 `utf8mb4` + `utf8mb4_bin` + `loc=UTC`） | 无（必填其一） |
| `YSMCLOSET_SQLITE_PATH` | SQLite 数据库文件路径（备选后端） | 无 |
| `YSMCLOSET_DATA_DIR` | 预览缓存与临时暂存目录 | `.data` |
| `YSMCLOSET_ALLOWED_ORIGINS` | 反向代理/跨域允许的 Origin（逗号分隔） | 空（仅同源） |
| `YSMCLOSET_AI_BASE_URL` | OpenAI 兼容 API Base URL（未设置则关闭 AI） | 空 |
| `YSMCLOSET_AI_API_KEY` | AI 接口密钥（本地 Ollama 可留空） | 空 |
| `YSMCLOSET_AI_MODEL` | AI 模型名称 | 空 |
| `YSMCLOSET_AI_TIMEOUT` | 单次 AI 请求超时 | `45s` |
| `YSMCLOSET_AI_MIN_CONFIDENCE` | 自动落库置信度阈值（`0.01`–`1.0`） | `0.75` |
| `YSMCLOSET_AI_VISION` | 启用贴图多模态视觉分类（最多 2 张 PNG/JPEG） | `false` |
| `YSMCLOSET_AI_AUTO_APPLY` | 后台分类作业是否自动写入标签 | `false` |
| `YSMCLOSET_AI_ALLOW_CREATE_TAGS` | 是否允许 AI 自动创建新标签 | `false` |

---

## CLI 命令一览

| 命令 | 用途 |
|---|---|
| `ysmcloset serve` | 启动 Web 服务（同源 API + 静态前端 + 后台作业循环） |
| `ysmcloset scan --root <路径>` | 对已登记的根目录立即执行一次对账扫描 |
| `ysmcloset doctor` | 检查沙箱能力、数据库连通性、表计数与解码开关 |
| `ysmcloset backup --out x.sql` | 一致性逻辑备份（MariaDB）或 `VACUUM INTO`（SQLite） |
| `ysmcloset restore --in x.sql` | 恢复备份（默认先备份当前现场） |
| `ysmcloset user-init` | 创建初始管理员并打印一次性口令 |
| `ysmcloset classify` | 调用已配置的 AI 分类器对模型进行批量或单条分类 |
| `ysmcloset mcp` | 以 stdio JSON-RPC 2.0 方式启动 MCP 服务 |
| `ysmcloset tags-sync --root <路径> [--apply]` | 文件名 ↔ 自定义标签同步（默认预演；`--apply` 会重命名源文件） |
| `ysmcloset groups <list\|merge\|split\|rename>` | 管理模型版本组：查看、合并、拆分、重命名 |
| `ysmcloset backfill-groups [--dry-run]` | 为引入版本组前入库的模型幂等回填组归属 |
| `ysmcloset migrate-from-sqlite` / `migrate-to-sqlite` | MariaDB ↔ SQLite 存储后端迁移 |
| `ysmcloset version` | 输出当前版本号 |

### MCP stdio 接入示例

```json
{
  "mcpServers": {
    "ysmcloset": {
      "command": "/usr/local/bin/ysmcloset",
      "args": ["mcp", "--db-dsn", "ysmcloset:password@tcp(127.0.0.1:3306)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true"]
    }
  }
}
```

---

## 目录结构

```text
cmd/ysmcloset              主服务与 CLI 入口
cmd/ysmcloset-worker       解析隔离 worker（stdin/stdout JSON，不监听网络）
cmd/ysmcloset-bench        基准测试工具
internal/app               用例层与端口定义（Store/Tx/Service）
internal/domain            领域类型与哨兵错误
internal/persistence/      MariaDB 与 SQLite 存储适配器
internal/policy            可见集与单条授权判定
internal/search            归一、词法与游标分页
internal/catalog           目录、标签、审核与批量更新用例
internal/scanner           安全遍历与摘要对账
internal/jobs              持久作业队列（租约、重试、心跳）
internal/formats           容器探测、解码与 worker 协议
internal/preview           ModelIR 校验与原子发布
internal/classifier        OpenAI 兼容多模态 AI 分类器
internal/mcpserver         MCP stdio JSON-RPC 2.0 服务
internal/httpapi           REST/SSE、中间件、DTO 与 OpenAPI 对齐
web/                       React + TypeScript + Three.js WebGL2 前端
packaging/docker/          Dockerfile、compose.yaml、.env.example
packaging/systemd/         systemd 服务单元与环境文件示例
tests/                     acceptance / parity / migration / perf 测试
```

---

## 测试与验证

```bash
. scripts/env.sh
. scripts/ci-local-mariadb.sh      # 启动本地 MariaDB 并导出 YSMCLOSET_DB_DSN
GOFLAGS="-mod=mod -buildvcs=false" bash scripts/ci.sh --quick
```

完整 CI 包含：`gofmt`、`go vet`、多平台交叉编译（`linux/amd64`、`windows/amd64`、`linux/arm64`）、全量 Go 测试、`tsc --noEmit && vite build`、Vitest 前端单测、无头 Chrome WebGL2 渲染验收（`scripts/verify-webgl.sh`）以及 OpenAPI 路由契约防漂移校验。

---

## 文档导航

- 部署指南：`docs/operations/deployment.md`（含 systemd、OCI 容器、反代配置）
- 运维手册：`docs/operations/runbook.md`
- 发布说明：`docs/operations/release-notes.md`
- 架构决策记录：`docs/adr/`
- 兼容性与性能基线：`docs/compat/`

---

## 已知边界

- **不可信输入不解码**：在无法创建 user namespace 的环境中，未标记「可信」的根目录仅做索引；可信根解码会携带 `TRUSTED_DECODE_WITHOUT_SANDBOX` 诊断。
- **`.ysm` 容器**：当前仅做头部探测与分桶，不解码加密 `.ysm` 载荷。
- **预览子集**：暂不支持控制器、MoLang 与音频，详见 `docs/compat/preview-subsets.md`。
- **OCI 运行验证**：`packaging/docker/` 已通过静态审查与核心构建命令校验；如在你的 Docker 环境中首次部署，请以 `docker compose up -d --build` 与 `/readyz` 探针结果为准。

---

## 许可证

本项目基于 [MIT License](LICENSE) 开源。  
Copyright (c) 2026 [LynnLin-beep](https://github.com/LynnLin-beep).
