#!/usr/bin/env bash
# 备份 → 破坏 → 恢复 → 校验 演练（MariaDB 版）。
#
# 在**临时数据库**里执行，不触碰任何真实数据。验证点：
#   1. mariadb-dump 备份能生成非空 SQL
#   2. 恢复后数据与备份一致（用表计数比对）
#   3. 恢复前的现场会被自动另存（默认行为，不可跳过以外的方式）
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh

if [ -z "${YSMCLOSET_DB_DSN:-}" ]; then
  . scripts/ci-local-mariadb.sh
fi

BIN="$ROOT/bin/ysmcloset"
if [ ! -x "$BIN" ]; then
  echo "先构建：go build -o bin/ysmcloset ./cmd/ysmcloset" >&2
  exit 1
fi

WORK="$(mktemp -d "$TMPDIR/ysmcloset-drill.XXXXXX" 2>/dev/null || mktemp -d)"
DATA="$WORK/data"
BACKUP="$WORK/backup.sql"
DB="ysmcloset_drill_$$"
trap 'rm -rf "$WORK"' EXIT

# 用管理员 DSN 建临时库（与 tests 里的做法一致）。
admin_exec() {
  "$ROOT/scripts/mariadb.sh" sql -e "$1" >/dev/null
}
admin_exec "DROP DATABASE IF EXISTS \`$DB\`; CREATE DATABASE \`$DB\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin; GRANT ALL PRIVILEGES ON \`$DB\`.* TO 'ysmcloset'@'localhost'; FLUSH PRIVILEGES;"

# 把 YSMCLOSET_DB_DSN 的库名换成临时库。
DRILL_DSN="$(printf '%s' "$YSMCLOSET_DB_DSN" | sed "s#/[^/?]*\(?\)#/$DB\1#")"
case "$DRILL_DSN" in
  *"/$DB"*) ;;
  *) echo "无法构造演练 DSN（原 DSN: $YSMCLOSET_DB_DSN）" >&2; exit 1 ;;
esac
cleanup() {
  admin_exec "REVOKE ALL PRIVILEGES ON \`$DB\`.* FROM 'ysmcloset'@'localhost'; DROP DATABASE IF EXISTS \`$DB\`;" || true
}
trap 'cleanup; rm -rf "$WORK"' EXIT

echo "== 1) 初始化并写入数据 =="
"$BIN" user-init --db-dsn "$DRILL_DSN" --data-dir "$DATA" --username drill --password 'drill-password-123' >/dev/null
"$ROOT/scripts/mariadb.sh" sql -e "USE \`$DB\`; INSERT INTO tags (id,type,name,canonical,created_at) VALUES ('tag_drill','custom','drill','drill',0);" >/dev/null
count() { "$BIN" doctor --db-dsn "$DRILL_DSN" --data-dir "$DATA" --json 2>/dev/null | grep -o "\"$1\": *[0-9]*" | grep -o '[0-9]*$' | head -1; }
users_before="$(count users)"
tags_before="$(count users)" # 占位，避免 set -u
tags_before="$("$ROOT/scripts/mariadb.sh" sql -N -B -e "SELECT COUNT(*) FROM \`$DB\`.tags" | tr -d '[:space:]')"
echo "   users=$users_before tags=$tags_before"

echo "== 2) 备份 =="
"$BIN" backup --db-dsn "$DRILL_DSN" --out "$BACKUP"
[ -s "$BACKUP" ] || { echo "备份文件为空" >&2; exit 1; }

echo "== 3) 破坏现场（往备份之后写入额外数据） =="
"$ROOT/scripts/mariadb.sh" sql -e "USE \`$DB\`; INSERT INTO tags (id,type,name,canonical,created_at) VALUES ('tag_extra','custom','extra','extra',0);" >/dev/null
after_corrupt="$("$ROOT/scripts/mariadb.sh" sql -N -B -e "SELECT COUNT(*) FROM \`$DB\`.tags" | tr -d '[:space:]')"
echo "   破坏后 tags=$after_corrupt"

echo "== 4) 恢复 =="
"$BIN" restore --db-dsn "$DRILL_DSN" --in "$BACKUP"

echo "== 5) 校验 =="
users_after="$(count users)"
tags_after="$("$ROOT/scripts/mariadb.sh" sql -N -B -e "SELECT COUNT(*) FROM \`$DB\`.tags" | tr -d '[:space:]')"
echo "   users=$users_after tags=$tags_after"
[ "$users_after" = "$users_before" ] || { echo "用户数不一致" >&2; exit 1; }
[ "$tags_after" = "$tags_before" ] || { echo "标签数未回到备份时点（tags=$tags_after want $tags_before）" >&2; exit 1; }
ls "$WORK"/backup.pre-restore.*.sql >/dev/null 2>&1 || { echo "未保留恢复前现场" >&2; exit 1; }

echo "== 演练通过 =="
echo "提醒：真实恢复后仍需重新对账源目录、失效旧会话、重新校验授权绑定（见 docs/operations/runbook.md）"
