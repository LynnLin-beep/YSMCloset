# syntax=docker/dockerfile:1
#
# YSMCloset 的 OCI 镜像（Linux 无头部署）。
#
# 状态：**未验证**。本环境没有 docker/podman/containerd，`docker build` 与 `docker run`
# 都**没有**执行过；本文件只做了人工逐行审查（无 hadolint 可用），并在
# docs/operations/deployment.md 里逐项标注了“未验证”的原因与复验命令。
#
# 构建（在仓库根）：
#   docker build -f packaging/docker/Dockerfile -t ysmcloset:dev .
#   docker build -f packaging/docker/Dockerfile --target runtime-debian -t ysmcloset:dev-debian .
#
# 两个运行目标：
#   runtime        distroless/static + nonroot：最小攻击面，**不含** mariadb 客户端，
#                  因此**不能**在容器内执行 `ysmcloset backup` / `ysmcloset restore`（见下方说明）。
#   runtime-debian debian-slim + mariadb-client + curl + tini：可以在容器内备份/恢复，
#                  体积更大。需要容器内备份时用这个 target。
#
# 关键约束（照抄设计稿 §2 与 internal/wire 的实现）：
#   1. ysmcloset-worker **必须**与 ysmcloset 放在同一目录。wire.workerPath() 先看
#      `filepath.Dir(os.Executable())/ysmcloset-worker`，再看 PATH；两处都找不到时
#      不会静默降级，而是在解码时报错。这里两个二进制都装到 /usr/local/bin/。
#   2. 数据目录只放预览缓存/暂存（wire.CacheRoot 与 <cache>/.staging），不放数据库。
#      distroless 镜像里没有 shell，无法 `mkdir`，所以目录由 build 阶段建好再 COPY。
#   3. 容器不持有数据库状态：MariaDB 是外部依赖（compose 里的 mariadb 服务或托管实例）。
#   4. 默认只监听 loopback；容器里必须监听 0.0.0.0 才能被同网络的反代访问，
#      因此端口**不要**直接 publish 到公网，用反代或 compose 的 127.0.0.1 绑定。

# ---- 前端构建 --------------------------------------------------------------
# 用固定小版本的基础镜像；升级 node 时同步 web/package.json 的 engines。
FROM node:22-bookworm AS web
WORKDIR /src/web
# --ignore-scripts：puppeteer 的 postinstall 会下载 Chromium（仅 e2e 需要，镜像构建不需要，
# 且会引入网络依赖与体积）。这也顺带绕开 pnpm 的 “ignored build scripts” 策略错误。
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN corepack enable && pnpm install --frozen-lockfile --ignore-scripts
COPY web/ ./
# 不直接 `pnpm build`：本仓库实测 `pnpm run build` 会先做依赖校验并在
# ERR_PNPM_IGNORED_BUILDS 上退出（见 docs/operations/deployment.md「已知问题」）。
RUN node node_modules/typescript/bin/tsc -p tsconfig.json --noEmit \
 && node node_modules/vite/bin/vite.js build

# ---- Go 构建 ---------------------------------------------------------------
FROM golang:1.26.11-bookworm AS build
# 若 golang 的 patch 级 tag 不存在，退到 golang:1.26-bookworm（go.mod 要求 1.26.11）。
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=mod
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/ysmcloset ./cmd/ysmcloset \
 && go build -trimpath -ldflags "-s -w" \
      -o /out/ysmcloset-worker ./cmd/ysmcloset-worker
# distroless 里没有 shell，无法创建/授权目录：在这里把数据目录建好，运行时直接 COPY。
RUN install -d -o 65532 -g 65532 -m 0750 /out/data

# ---- 运行目标 A：distroless（默认）-----------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot AS runtime
ARG VERSION=dev
LABEL org.opencontainers.image.title="YSMCloset Model Manager" \
      org.opencontainers.image.description="YSMCloset（索引/检索/审核/预览）" \
      org.opencontainers.image.version="${VERSION}"
# 两个二进制必须在同一目录（workerPath 先看同目录）。
COPY --from=build /out/ysmcloset /out/ysmcloset-worker /usr/local/bin/
COPY --from=web /src/web/dist /usr/local/share/ysmcloset/web
COPY --from=build --chown=65532:65532 /out/data /var/lib/ysmcloset
ENV YSMCLOSET_DATA_DIR=/var/lib/ysmcloset
# YSMCLOSET_DB_DSN 必须由运行方注入：docker run -e YSMCLOSET_DB_DSN=... 或 compose 的 environment。
# 没有隐式默认值（storageArgs 会直接报错退出）。
USER nonroot:nonroot
EXPOSE 8080
# 健康检查：镜像里没有 curl，用 `ysmcloset doctor`（它只连数据库、不做 HTTP 请求）。
# 语义是“数据库可达 + schema 版本可读”，不是“HTTP 已就绪”；反代侧仍应探测 /healthz。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["/usr/local/bin/ysmcloset", "doctor", "--json"]
ENTRYPOINT ["/usr/local/bin/ysmcloset"]
# 容器内必须监听 0.0.0.0；对外只通过同网络反代暴露（不要 -p 0.0.0.0:8080:8080）。
CMD ["serve", "--addr", "0.0.0.0:8080", "--data-dir", "/var/lib/ysmcloset", "--web-dir", "/usr/local/share/ysmcloset/web"]

# ---- 运行目标 B：debian-slim + mariadb 客户端 ------------------------------
# 需要在容器内做 `ysmcloset backup` / `ysmcloset restore` 时用这个 target（dbadmin.go 的 findTool
# 会先看 YSMCLOSET_MARIADB_DUMP，再找仓库相对路径，最后才是 PATH；这个镜像把客户端放进 PATH）。
FROM debian:bookworm-slim AS runtime-debian
ARG VERSION=dev
LABEL org.opencontainers.image.title="YSMCloset Model Manager (with MariaDB client)" \
      org.opencontainers.image.version="${VERSION}"
RUN apt-get update \
 && apt-get install -y --no-install-recommends mariadb-client curl tini ca-certificates tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 10001 --home-dir /var/lib/ysmcloset --shell /usr/sbin/nologin ysmcloset \
 && install -d -o ysmcloset -g ysmcloset -m 0750 /var/lib/ysmcloset
COPY --from=build /out/ysmcloset /out/ysmcloset-worker /usr/local/bin/
COPY --from=web /src/web/dist /usr/local/share/ysmcloset/web
ENV YSMCLOSET_DATA_DIR=/var/lib/ysmcloset
USER ysmcloset:ysmcloset
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:8080/readyz"]
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ysmcloset"]
CMD ["serve", "--addr", "0.0.0.0:8080", "--data-dir", "/var/lib/ysmcloset", "--web-dir", "/usr/local/share/ysmcloset/web"]
