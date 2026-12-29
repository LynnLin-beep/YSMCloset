# OCI 镜像的静态审查记录（`packaging/docker/Dockerfile`）

本环境**没有** docker / podman / containerd / hadolint，`docker build` 与 `docker run` 都
不可能执行。因此这一份是**人工逐块审查**，并把“不依赖 docker 也能真跑的部分”实际跑了一遍。

- 审查日期：2026-11-20
- 审查对象：`Dockerfile`、`.dockerignore`、`compose.yaml`
- 结论：**未验证**（不能标“已验证”）。可验证的是构建命令本身、前端构建、构建上下文体积，
  以及运行期的路径约束（worker 同目录、数据目录、前端目录）。

## 1. 离线可验证项（真实执行过的）

| 项 | 命令 | 结果 |
|---|---|---|
| Go 构建命令与 ldflags 注入 | `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=0.1.0-dockercheck" -o /tmp/ysmcloset ./cmd/ysmcloset` | 通过；产出 13.8 MB；`./ysmcloset version` 输出 `0.1.0-dockercheck` |
| worker 构建命令 | `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /tmp/ysmcloset-worker ./cmd/ysmcloset-worker` | 通过；产出 3.4 MB |
| 前端构建命令（镜像里用的显式 node 调用） | `node node_modules/typescript/bin/tsc -p tsconfig.json --noEmit && node node_modules/vite/bin/vite.js build` | 通过；`web/dist/{index.html,assets/*}` 产出，35 modules，约 0.3 s |
| COPY 源路径都存在 | `web/package.json`、`web/pnpm-lock.yaml`、`web/pnpm-workspace.yaml`、`go.mod`、`go.sum`、`cmd/ysmcloset`、`cmd/ysmcloset-worker` | 全部存在 |
| 镜像 build 阶段的工具路径存在 | `web/node_modules/typescript/bin/tsc`、`web/node_modules/vite/bin/vite.js` | 存在（`pnpm install --ignore-scripts` 会产出同样布局） |
| 构建上下文体积（.dockerignore 的必要性） | `du -sh .toolchain` = **4.2 G**，`.git` = 15 M，`bin` = 25 M | 不排除会让上下文膨胀 4 G+，多数 CI 直接失败/极慢 |

## 2. 逐块审查

### 2.1 `# syntax=docker/dockerfile:1`

- BuildKit 前端指令。只用标准指令（`FROM/COPY/RUN/ENV/USER/ARG/LABEL/HEALTHCHECK/ENTRYPOINT/CMD`），
  不依赖任何第三方 frontend 特性；即使该行被忽略也能构建。

### 2.2 前端阶段 `FROM node:22-bookworm AS web`

- `corepack enable` 后 `pnpm install --frozen-lockfile --ignore-scripts`：
  - `--frozen-lockfile`：lock 与 package.json 不一致时**失败**而不是静默改树（可复现）。
  - `--ignore-scripts` 的必要性不是“图快”：本仓库实测 `pnpm run build` 会先做依赖校验并在
    `ERR_PNPM_IGNORED_BUILDS (puppeteer@25.18.1)` 上以退出码 1 中止（见 `docs/operations/deployment.md`
    的「已知问题」）。puppeteer 只在 e2e 用（下载 Chromium 需外网、体积大），镜像构建不需要它。
- 构建用显式 `tsc` + `vite`，而不是 `pnpm run build`：同上，绕开 pnpm 的依赖校验前置步骤。
- 风险：`node:22` 与 `web/package.json` 里的 vite 8 / TypeScript 5.9 组合**未在容器内验证**；
  本机 node 版本与 22 的差异未核对。
- 已核对：`vite.config.ts` 的 `outDir` 默认 `dist`，与 `COPY --from=web /src/web/dist` 一致。

### 2.3 Go 阶段 `FROM golang:1.26.11-bookworm AS build`

- `CGO_ENABLED=0`：与 `scripts/env.sh` 一致（SQLite 走 `modernc.org/sqlite` 纯 Go 实现，
  MariaDB 走纯 Go 驱动），因此 distroless 静态镜像可用。
- `go mod download` 先于 `COPY . .`：让依赖层可缓存。**未**挂 `--mount=type=cache`，属可选优化。
- `golang:1.26.11-bookworm` 的 tag 未实机拉取；若该 patch tag 不存在，退到 `golang:1.26-bookworm`（文件里已注明）。
- `install -d -o 65532 -g 65532 -m 0750 /out/data`：distroless 运行镜像里没有 shell/mkdir，
  数据目录必须在 build 阶段建好并带 uid 65532（distroless `nonroot` 的 uid/gid），否则挂卷后不可写。
- 没有 `ENV GOTOOLCHAIN=local`：go.mod 的 `go 1.26.11` 与镜像一致，不需要联网下载工具链。

### 2.4 运行目标 A `gcr.io/distroless/static-debian12:nonroot`

- **worker 同目录**：`COPY --from=build /out/ysmcloset /out/ysmcloset-worker /usr/local/bin/` 把两个二进制放在
  同一目录。这是硬要求——`internal/wire` 的 `workerPath()` 先看 `filepath.Dir(os.Executable())/ysmcloset-worker`，
  再看 `PATH`，都没有时**不降级**，解码时才报 `WORKER_START`。分开放（例如把 worker 放到 /usr/bin）
  会让镜像“能启动、能检索、但预览永远失败”，是最容易漏的部署错误。
- `HEALTHCHECK` 用 `ysmcloset doctor --json`：distroless static 里没有 curl/wget/shell，`CMD ["..."]`
  形式（exec 形式）不经过 shell，可行。但它只校验**数据库连通与 schema 可读**，不校验 HTTP；
  HTTP 就绪应由反代探测 `/healthz`。这一点已写进 deployment.md，不要当成“HTTP 健康检查”。
- `USER nonroot:nonroot` + `EXPOSE 8080` + `CMD serve --addr 0.0.0.0:8080`：容器内必须监听
  0.0.0.0（否则端口映射无效）；对外只经反代，compose 里已把 publish 绑到 `127.0.0.1`。
- `ENTRYPOINT ["/usr/local/bin/ysmcloset"]` + `CMD [serve ...]`：`docker compose run --rm ysmcloset user-init ...`
  因此可用（覆盖 CMD，保留 ENTRYPOINT）。
- **已知缺口**：distroless 里**没有 `mariadb-dump` / `mariadb` 客户端**，而 `cmd/ysmcloset/dbadmin.go`
  的 `findTool` 只在 `YSMCLOSET_MARIADB_DUMP`/`YSMCLOSET_MARIADB_ROOT`/仓库相对路径/`PATH` 里找。
  结论：**这个 target 不能执行 `ysmcloset backup` / `ysmcloset restore`**。需要容器内备份时用下面的 target B，
  或在宿主机/独立备份作业里跑 `mariadb-dump`（deployment.md 给了两种做法）。
- `COPY --from=web /src/web/dist /usr/local/share/ysmcloset/web`：所有权是 root，服务只需读，
  非 root 用户可读（distroless 默认 0755）——满足；但 `--web-dir` 指向不存在的目录时
  `ysmcloset serve` 会 panic（本机已复现，见 deployment.md「已知问题」），所以容器**必须**带前端产物。

### 2.5 运行目标 B `debian:bookworm-slim`（`--target runtime-debian`）

- 装 `mariadb-client` 是为了让容器内 `ysmcloset backup/restore` 可用；`curl` 让 HEALTHCHECK 能探 HTTP；
  `tini` 作 PID 1 收尸（服务会 fork worker 子进程，PID 1 若不回收僵尸会堆积）。
- `useradd --system --uid 10001`：与 target A 的 uid **不同**（65532 vs 10001）。挂同一份数据卷
  交叉运行两个 target 时要注意目录属主，否则不可写。这是有意留的“同一份档案、两套运行时”的坑，
  已在 deployment.md 写明。
- `apt-get` 需要网络；离线环境需预置镜像或自建 base。

### 2.6 `.dockerignore`

- **位置问题（重要）**：Docker 只读取**构建上下文根**的忽略文件。本文件放在 `packaging/docker/`
  下（写作用域限制），因此必须 `docker buildx build --ignorefile packaging/docker/.dockerignore ...`
  或先 `cp packaging/docker/.dockerignore .dockerignore`。文件头已写明，deployment.md 也给了命令。
- 排除 `.toolchain/`（4.2 G）、`.git`、`bin/`、`.data/`、`tests/`、`fixtures/`、`web/node_modules/`。
  `fixtures/` 里是格式样本（部分可能受限），不该进镜像层。
- 保留 `cmd/`、`internal/`、`api/`、`web/`、`go.mod`、`go.sum`。

### 2.7 `compose.yaml`

- `mariadb:10.11` + `--character-set-server=utf8mb4 --collation-server=utf8mb4_bin`：与
  ADR 0001 一致（归一在应用层，库层不做折叠）。
- `depends_on: condition: service_healthy` + 官方镜像自带 `healthcheck.sh --connect --innodb`：
  避免“数据库还没接受连接就启动 ysmcloset”。注意：`healthcheck.sh` 的存在依据是官方镜像文档，
  **未在本机验证**。
- 3306 不 publish：只走 compose 网络。
- `read_only: true` + `tmpfs /tmp`：rootfs 只读。风险：`ysmcloset` 若在某处写非数据目录（例如把缓存写到
  cwd），会以 `EROFS` 失败——本机审查 `internal/wire` 只写 `<data-dir>/cache` 与 `<data-dir>/cache/.staging`，
  但**没有**在只读 rootfs 下实测过。
- 应用账号权限：官方镜像创建的 `MARIADB_USER` 对 `MARIADB_DATABASE` 有全部权限，够迁移用
  （`CREATE/ALTER/INDEX/REFERENCES`）。托管数据库按 runbook §7 的最小授权模板给。
- 口令 `@:/?` 需 percent-encode：DSN 是 URL 形态，文件里已注明。

## 3. 未验证项与复验命令（在装有 docker 的机器上执行）

```bash
# 1) 语法与构建（第一次会拉基础镜像；如需 arm64 也一并构建）
docker buildx build --ignorefile packaging/docker/.dockerignore \
  -f packaging/docker/Dockerfile -t ysmcloset:dev --platform linux/amd64 --load .
docker build -f packaging/docker/Dockerfile --target runtime-debian -t ysmcloset:dev-debian .

# 2) 静态检查（如果装了 hadolint）
hadolint packaging/docker/Dockerfile

# 3) 运行期关键约束：worker 必须与 ysmcloset 同目录
docker run --rm --entrypoint /usr/local/bin/ysmcloset ysmcloset:dev doctor --json | head -20   # 需要 YSMCLOSET_DB_DSN
docker run --rm --entrypoint /bin/ls ysmcloset:dev /usr/local/bin          # 期望同时看到 ysmcloset 与 ysmcloset-worker
                                                                     # （distroless 无 ls → 见下）

# 4) 端到端
export YSMCLOSET_DB_PASSWORD=devpassword YSMCLOSET_DB_ROOT_PASSWORD=rootpassword
docker compose -f packaging/docker/compose.yaml up -d --build
curl -s localhost:8080/healthz
docker compose -f packaging/docker/compose.yaml run --rm --no-deps ysmcloset user-init \
  --data-dir /var/lib/ysmcloset --username admin
docker compose logs --tail=50 ysmcloset
docker compose down -v
```

第 3 步里 distroless 没有 `ls`，要么用 `docker create`+`docker export`+`tar -tf` 检查文件列表，
要么直接依赖第 4 步的端到端结果。**在跑完第 4 步并把输出贴进部署文档之前，OCI 形态一律标“未验证”。**
