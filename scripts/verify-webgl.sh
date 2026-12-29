#!/usr/bin/env bash
# 浏览器真机验收：用仓库内的 Chrome（headless + SwiftShader）打开构建产物，
# 渲染一份由后端产出的 ModelIR，并对像素做断言。
#
# 验证什么（缺一不可）：
#   1. 真 WebGL2 可用（不是 mock）
#   2. IR 能加载并渲染出非背景像素（几何确实画出来了）
#   3. 播放动画 + seek 后画面与绑定姿态不同（动画真的驱动了骨骼）
#   4. 没有加载警告与页面错误（贴图成功）
#
# 前置：scripts/install-chrome.sh（一次性）、pnpm -C web install。
# 产物：docs/evidence/webgl-verify.png（截图，便于人工复核）
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh
. scripts/chrome-env.sh

PORT="${YSMCLOSET_VERIFY_PORT:-18999}"
URL="http://127.0.0.1:$PORT/verify.html"
SHOT="$ROOT/docs/evidence/webgl-verify.png"
LOG="$ROOT/.toolchain/tmp/verify-webgl.log"

step() { printf '\n\033[1m== %s ==\033[0m\n' "$1"; }

step "构建前端（含 verify 入口）"
pnpm -C web build >/dev/null

step "启动静态服务器（$PORT）"
mkdir -p "$ROOT/.toolchain/tmp" "$(dirname "$SHOT")"
go run ./tools/devserve -dir web/dist -addr "127.0.0.1:$PORT" > "$LOG" 2>&1 &
SERVER_PID=$!
cleanup() {
  kill "$SERVER_PID" 2>/dev/null || true
  wait "$SERVER_PID" 2>/dev/null || true
}
trap cleanup EXIT

for _ in $(seq 1 50); do
  if curl -fsS -o /dev/null "$URL" 2>/dev/null; then
    break
  fi
  sleep 0.2
done
curl -fsS -o /dev/null "$URL" || { echo "静态服务器未就绪：" >&2; tail -20 "$LOG" >&2; exit 1; }

step "用真浏览器渲染并断言"
set +e
result="$(node web/scripts/verify-webgl.mjs "$URL" "$SHOT" 2>"$ROOT/.toolchain/tmp/verify-node.log")"
status=$?
set -e
echo "浏览器输出：${result:-（空）}"

fail=0
check() {
  local pattern="$1" why="$2"
  if printf '%s' "$result" | grep -q "$pattern"; then
    printf '  \033[32m✓\033[0m %s\n' "$why"
  else
    printf '  \033[31m✗\033[0m %s（期望匹配 %s）\n' "$why" "$pattern"
    fail=1
  fi
}
check 'WEBGL2:ok'        'WebGL2 可用'
check 'OK:yes'           '整体判据通过'
check 'POSE_CHANGED:yes' '动画驱动了骨骼（seek 后画面变化）'
check 'WARNINGS:0'       '没有加载警告'
colored="$(printf '%s' "$result" | grep -o 'BIND_COLORED:[0-9]*' | cut -d: -f2 || true)"
if [ -n "${colored:-}" ] && [ "$colored" -gt 0 ]; then
  printf '  \033[32m✓\033[0m 渲染出非背景像素（%s px）\n' "$colored"
else
  printf '  \033[31m✗\033[0m 没有渲染出非背景像素（BIND_COLORED=%s）\n' "${colored:-?}"
  fail=1
fi

if [ -f "$SHOT" ]; then
  printf '\n截图：%s（%s 字节）\n' "$SHOT" "$(stat -c%s "$SHOT")"
else
  echo "警告：没有生成截图" >&2
fi

if [ "$status" -ne 0 ] || [ "$fail" -ne 0 ]; then
  echo -e "\n\033[31m浏览器验收失败\033[0m" >&2
  [ -s "$ROOT/.toolchain/tmp/verify-node.log" ] && tail -20 "$ROOT/.toolchain/tmp/verify-node.log" >&2
  exit 1
fi
echo -e "\n\033[1;32m浏览器验收通过\033[0m"
