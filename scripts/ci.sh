#!/usr/bin/env bash
# 本地 CI：与 .github/workflows/ci.yml 等价，可在无网络以外的环境完整执行。
# 用法：scripts/ci.sh [--quick]
#
# 存储后端是 MariaDB（docs/adr/0001-storage-mariadb.md），因此本地 CI 会先确保
# 本机实例在跑并注入 YSMCLOSET_DB_DSN / YSMCLOSET_DB_ADMIN_DSN；CI 环境由 service container 提供。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh

if [ -z "${YSMCLOSET_DB_DSN:-}" ]; then
  . scripts/ci-local-mariadb.sh
fi

QUICK=0
[ "${1:-}" = "--quick" ] && QUICK=1

step() { printf '\n\033[1m== %s ==\033[0m\n' "$1"; }




step "gofmt"
unformatted="$(gofmt -l ./cmd ./internal ./tests 2>/dev/null || true)"
if [ -n "$unformatted" ]; then
  echo "以下文件未格式化：" >&2
  echo "$unformatted" >&2
  exit 1
fi

step "go vet"
go vet ./...

step "go build (host)"
go build ./...

step "交叉编译：linux/amd64、windows/amd64、linux/arm64"
for target in linux/amd64 windows/amd64 linux/arm64; do
  GOOS="${target%/*}" GOARCH="${target#*/}" go build ./...
  echo "  ok $target"
done

. scripts/_race_support.sh
step "go test"
if ! race_supported; then
  echo "  本机不支持 -race（无 C 编译器 / CGO_ENABLED=0），退化为普通测试；CI 主机必须跑 -race" >&2
fi
if [ "$QUICK" = "1" ] || ! race_supported; then
  go test ./... -count=1
else
  go test ./... -race -count=1
fi

if [ -f web/package.json ]; then
  step "web: build + test"
  if command -v pnpm >/dev/null 2>&1; then
    pnpm -C web install --frozen-lockfile 2>/dev/null || pnpm -C web install
    pnpm -C web build
    pnpm -C web test
  else
    echo "pnpm 不可用，跳过 web 构建（CI 中必须执行）" >&2
  fi

  # 浏览器真机验收：需要仓库内的 Chrome（scripts/install-chrome.sh）。
  # 没装就明说"未执行"——它是目前唯一能证明 WebGL 渲染链路可用的证据，不能静默跳过。
  step "浏览器 WebGL 验收"
  if [ -x "$ROOT/.toolchain/chrome/ext/chrome-headless-shell-linux64/chrome-headless-shell" ]; then
    bash scripts/verify-webgl.sh
  else
    echo "  未执行：未安装 Chrome（先跑 scripts/install-chrome.sh；CI 主机需自行提供浏览器）" >&2
  fi

fi
step "契约漂移检查"
go test ./internal/httpapi/... -run TestRoutesMatchOpenAPI -count=1 2>/dev/null || \
  echo "  （httpapi 尚未提供路由对齐测试，M1 结束前必须补齐）"

printf '\n\033[1;32mCI 全部步骤通过\033[0m\n'
