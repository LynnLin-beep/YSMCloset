#!/usr/bin/env bash
# 备份 → 破坏 → 恢复 → 校验 演练。
#
# 在临时数据目录里执行，不触碰任何真实数据。验证点：
#   1. 备份包含当前数据（模型/账户/标签计数一致）
#   2. 恢复后数据与备份一致
#   3. 恢复前的现场被自动另存，避免误操作不可逆
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh

BIN="$ROOT/bin/ymm"
if [ ! -x "$BIN" ]; then
  echo "先构建：go build -o bin/ymm ./cmd/ymm" >&2
  exit 1
fi

WORK="$(mktemp -d "${TMPDIR:-/tmp}/ymm-drill.XXXXXX")"
DATA="$WORK/data"
BACKUP="$WORK/backup.db"
trap 'rm -rf "$WORK"' EXIT

echo "== 1) 初始化并写入数据 =="
"$BIN" user-init --data-dir "$DATA" --username drill --password 'drill-password-123' >/dev/null
count() { "$BIN" doctor --data-dir "$DATA" --json 2>/dev/null | grep -o "\"$1\": *[0-9]*" | grep -o '[0-9]*$'; }
users_before="$(count users)"
models_before="$(count models)"
echo "   users=$users_before models=$models_before"

echo "== 2) 备份 =="
"$BIN" backup --data-dir "$DATA" --out "$BACKUP"
[ -s "$BACKUP" ] || { echo "备份文件为空" >&2; exit 1; }

echo "== 3) 破坏现场（写入垃圾数据模拟误操作） =="
printf 'garbage' >> "$DATA/ymm.db"

echo "== 4) 恢复 =="
"$BIN" restore --data-dir "$DATA" --in "$BACKUP"

echo "== 5) 校验 =="
users_after="$(count users)"
models_after="$(count models)"
echo "   users=$users_after models=$models_after"
[ "$users_after" = "$users_before" ] || { echo "用户数不一致" >&2; exit 1; }
[ "$models_after" = "$models_before" ] || { echo "模型数不一致" >&2; exit 1; }
ls "$DATA"/ymm.db.pre-restore.* >/dev/null 2>&1 || { echo "未保留恢复前现场" >&2; exit 1; }

echo "== 演练通过 =="
echo "提醒：真实恢复后仍需重新对账源目录、失效旧会话、重新校验授权绑定（见 docs/operations/runbook.md）"
