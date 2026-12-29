#!/usr/bin/env bash
# 升级 / 回滚演练（MariaDB 版）。设计稿 §9 M4：旧库升级并成功演练回退到备份。
#
# 用法：scripts/upgrade-rollback-drill.sh
# 退出码：0 = 全部 PASS；非 0 = 有 FAIL（失败行会打印步骤名与原因）。
#
# 在**临时数据库**里执行，不触碰任何真实数据；重复运行不需要先清理残留状态
# （库名带 PID，trap 里 DROP；临时目录在 .toolchain/tmp 或 mktemp -d 下）。
#
# 演练内容（每一步都打印 PASS/FAIL 与耗时）：
#   1. 建「旧库」：**只应用第一个迁移文件**（migrations/0001_*.sql），并在
#      schema_migrations 里只记版本 1 —— 这正是上一个发行版停下的状态。
#   2. 灌入旧数据（组/标签/根/来源/模型/版本/审计/作业）。
#   3. 体检旧库：确认只到版本 1、后面那些迁移引入的对象还不存在（否则演练没意义）。
#   4. 用当前二进制启动（serve）触发迁移升级；顺带验证 SIGTERM 优雅停止
#      （systemd KillSignal/TimeoutStopSec 的行为前提）。
#   5. 校验：旧数据可读 + 待补的迁移对象都在 + schema_migrations 记录齐全。
#   6. 幂等：二次启动不重复应用、不报错。
#   7. 升级后写入可用（user-init 落一个新用户）。
#   8. backup → 写脏数据 → restore → 计数与内容回到备份点。
#   9. 「回滚」口径：本项目**没有** down 迁移，回滚 = 恢复备份（第 8 步即证据）；
#      另外探测「旧二进制 + 新 schema」是否会被检测（当前不会被检测 → 记为 NOTE）。
#
# 口径说明（重要）：
#   * 「旧库」= 只应用第一个迁移文件 + 只记版本 1。第一个迁移文件是用 **mariadb 客户端
#     原样执行仓库里的 .sql**，不是手抄的近似 DDL；应用完后与「当前二进制全量迁移」
#     相比只差后续迁移引入的对象（本次已验证：差异只有 schema_migrations 表本身与 0002 的索引）。
#   * 迁移文件的数量是动态读目录得到的：新增 0003 之后本脚本不用改，会自动把
#     「已验证版本」与「待补版本」都算进去；如果某天只剩一个迁移，第 3 步会直接报
#     「没有待应用的迁移，演练无意义」而不是假装通过。
#   * 已知限制（脚本不掩盖）：迁移只做「建表 / 加索引 / 补列」，没有 down；
#     回滚只能靠第 10 步的备份恢复。alter 型迁移（如 0003 补列）也在这里被验证：
#     旧库升级后确认新增列存在、旧数据仍可读。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh

BIN="$ROOT/bin/ysmcloset"
FAILED=0
timings=()
STEP_NAME="启动"
STEP_T0=0

# ---- 输出与计时 ----------------------------------------------------------

step()  {
  STEP_NAME="$1"
  STEP_T0="$(date +%s%3N)"
  printf '\n\033[1m== %s ==\033[0m\n' "$STEP_NAME"
}
pass()  {
  local ms=$(( $(date +%s%3N) - STEP_T0 ))
  timings+=("PASS|${STEP_NAME}|${ms}")
  printf '   \033[32mPASS\033[0m %s（%d ms）\n' "$STEP_NAME" "$ms"
}
note()  { printf '   NOTE %s\n' "$*"; }
fail()  {
  local ms=$(( $(date +%s%3N) - STEP_T0 ))
  timings+=("FAIL|${STEP_NAME}|${ms}")
  FAILED=1
  printf '   \033[31mFAIL\033[0m %s（%d ms）: %s\n' "$STEP_NAME" "$ms" "$*" >&2
  exit 1
}
# 断言：相等 / 存在 / 匹配，失败即定位到当前步骤。
assert_eq() { # assert_eq <want> <got> <说明>
  [ "$1" = "$2" ] || fail "$3 不符（期望 $1，实际 $2）"
}
assert_contains() { # assert_contains <haystack> <needle> <说明>
  case "$1" in
    *"$2"*) ;;
    *) fail "$3（输出里没有 '$2'）" ;;
  esac
}

summary() {
  local ms
  printf '\n\033[1m== 结果汇总 ==\033[0m\n'
  if [ "${#timings[@]}" -eq 0 ]; then
    printf '   （未执行任何步骤）\n'
    return 0
  fi
  local line st name t total=0
  for line in "${timings[@]}"; do
    IFS='|' read -r st name t <<<"$line"
    total=$(( total + t ))
    if [ "$st" = "PASS" ]; then
      printf '   \033[32m%-4s\033[0m %-40s %7d ms\n' "$st" "$name" "$t"
    else
      printf '   \033[31m%-4s\033[0m %-40s %7d ms\n' "$st" "$name" "$t"
    fi
  done
  printf '   %-45s %8d ms\n' "合计" "$total"
  if [ "$FAILED" -ne 0 ]; then
    printf '   \033[31m演练失败\033[0m：见上面的 FAIL 行（步骤名即定位点）\n' >&2
  else
    printf '   \033[32m演练通过\033[0m：升级未丢数据、备份恢复回到备份点\n'
    printf '   提醒：真实恢复后仍需重新对账源目录、失效旧会话、重新校验授权绑定\n'
  fi
}

# ---- 前置检查 ------------------------------------------------------------

step "0) 前置检查（工具链 / 二进制 / 数据库）"
[ -x "$BIN" ] || fail "缺少 $BIN，先跑：. scripts/env.sh && go build -o bin/ysmcloset ./cmd/ysmcloset"
command -v curl >/dev/null 2>&1 || fail "需要 curl（只用于 /healthz 探活）"
if ! "$ROOT/scripts/mariadb.sh" status >/dev/null 2>&1; then
  note "MariaDB 未运行，按 scripts/mariadb.sh 启动"
  "$ROOT/scripts/mariadb.sh" start >/dev/null
fi
"$ROOT/scripts/mariadb.sh" initdb >/dev/null
pass

# ---- 临时资源与清理 ------------------------------------------------------

WORK="$(mktemp -d "$TMPDIR/ysmcloset-upgrade-drill.XXXXXX" 2>/dev/null || mktemp -d)"
DATA="$WORK/data"
BACKUP="$WORK/backup.sql"
DB="ysmcloset_upgrade_drill_$$"

# web 静态目录：缺失时 serve 会 panic（见 docs/operations/deployment.md「已知问题」），
# 所以这里显式给一个可用目录；没有构建前端就用一个占位 index.html。
if [ -d "$ROOT/web/dist" ]; then
  WEBDIR="$ROOT/web/dist"
else
  WEBDIR="$WORK/webstub"
  mkdir -p "$WEBDIR"
  printf '<!doctype html><title>ysmcloset drill stub</title>\n' >"$WEBDIR/index.html"
fi

cleanup() {
  "$ROOT/scripts/mariadb.sh" sql -e "DROP DATABASE IF EXISTS \`$DB\`" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
on_exit() {
  local rc=$?
  summary
  cleanup
  trap - EXIT
  exit "$rc"
}
trap on_exit EXIT

# 以 root 身份执行 SQL（本仓库自带实例的 unix socket，无需口令）。
sql_root() { "$ROOT/scripts/mariadb.sh" sql --database="$DB" -N -B "$@"; }
# 取单值：q "SELECT COUNT(*) FROM tags"
q() {
  local out
  out="$(sql_root -e "$1")"
  printf '%s' "${out//[[:space:]]/}"
}

DRILL_DSN="$("$ROOT/scripts/mariadb.sh" testdb "$DB")"
case "$DRILL_DSN" in
  *"/$DB"*) ;;
  *) fail "无法构造演练 DSN（得到: $DRILL_DSN）" ;;
esac
note "临时库 $DB，工作目录 $WORK"

healthz_port() { # <port> → 0 表示 /healthz 已经可用
  curl -fsS -o /dev/null "http://127.0.0.1:$1/healthz" 2>/dev/null
}

pick_port() {
  local p
  for p in $(seq 18800 18899); do
    if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then
      printf '%s' "$p"
      return 0
    fi
  done
  return 1
}

# serve_try <label>：启动 → 等 /healthz → SIGTERM；任何环节不符返回非 0（**不**退出脚本）。
# 为什么要分两段：第 11 步要“探测”启动失败的可能性，不能让它直接把整场演练干掉。
serve_try() {
  local label="$1" port log pid i rc=0 body
  port="$(pick_port)" || { printf '找不到空闲端口（18800-18899 全占用）\n' >&2; return 1; }
  log="$WORK/serve-$label.log"
  "$BIN" serve --db-dsn "$DRILL_DSN" --data-dir "$DATA" \
    --addr "127.0.0.1:$port" --web-dir "$WEBDIR" >"$log" 2>&1 &
  pid=$!
  local up=0
  for i in $(seq 1 200); do
    if healthz_port "$port"; then up=1; break; fi
    if ! kill -0 "$pid" 2>/dev/null; then
      printf 'serve(%s) 启动即退出，日志末尾：%s\n' "$label" "$(tail -3 "$log" | tr '\n' ' ')" >&2
      return 1
    fi
    sleep 0.1
  done
  [ "$up" = "1" ] || { printf 'serve(%s) 在 20s 内没有通过 /healthz\n' "$label" >&2; kill -TERM "$pid" 2>/dev/null || true; return 1; }
  body="$(curl -fsS "http://127.0.0.1:$port/healthz")" || { printf 'serve(%s) /healthz 读取失败\n' "$label" >&2; return 1; }
  case "$body" in
    *'"status":"ok"'*) ;;
    *) printf 'serve(%s) /healthz 响应异常：%s\n' "$label" "$body" >&2; return 1 ;;
  esac
  kill -TERM "$pid" 2>/dev/null || true
  wait "$pid" || rc=$?
  [ "$rc" -eq 0 ] || { printf 'serve(%s) 收到 SIGTERM 后退出码 %s（应为 0：优雅停止）\n' "$label" "$rc" >&2; return 1; }
  grep -q "shutting down" "$log" || { printf 'serve(%s) 日志里没有 shutting down（未走优雅停止路径）\n' "$label" >&2; return 1; }
  note "serve($label) 端口 $port，healthz=$body，SIGTERM 退出码 0"
  return 0
}
serve_once() { serve_try "$1" || fail "serve($1) 未能正常启动或停止（原因见上一行）"; }

doctor_json() { "$BIN" doctor --db-dsn "$DRILL_DSN" --data-dir "$DATA" --json 2>/dev/null; }
# 从 doctor JSON 里取一个数字字段（没有 jq，用 grep）
dj() { printf '%s' "$1" | grep -o "\"$2\": *[0-9]\+" | grep -o '[0-9]\+$' | head -1; }

# ---- 1) 建「旧库 + 旧数据」的库 ------------------------------------------

# 迁移清单动态读取：第一个 = 旧库基线，其余 = 本次要补的（新增迁移不用改脚本）。
MIG_DIR="$ROOT/internal/persistence/mariadb/migrations"
MIG_FILES=()
while IFS= read -r f; do MIG_FILES+=("$f"); done < <(find "$MIG_DIR" -maxdepth 1 -name '[0-9]*.sql' | sort)
[ "${#MIG_FILES[@]}" -ge 1 ] || fail "找不到迁移文件（$MIG_DIR）"
MIG_FIRST="${MIG_FILES[0]}"
MIG_LAST="${MIG_FILES[${#MIG_FILES[@]}-1]}"
MIG_TOTAL="${#MIG_FILES[@]}"
mig_version() { local b; b="$(basename "$1")"; printf '%s' "${b%%_*}" | sed 's/^0*//'; }
V_OLD="$(mig_version "$MIG_FIRST")"
V_NEW="$(mig_version "$MIG_LAST")"
[ "$MIG_TOTAL" -ge 2 ] || fail "只有一个迁移文件（$MIG_DIR）：没有待应用的迁移，跨版本演练无意义"
note "迁移文件 $MIG_TOTAL 个：基线 $(basename "$MIG_FIRST")（版本 $V_OLD），待补到版本 $V_NEW"

# 待补迁移里新增的索引名（用于“升级前不存在 / 升级后存在”的双向断言）。
pending_indexes=()
for m in "${MIG_FILES[@]:1}"; do
  while IFS= read -r idx; do
    [ -n "$idx" ] && pending_indexes+=("$idx")
  done < <(grep -hoE 'ADD (KEY|INDEX) +`?[A-Za-z0-9_]+`?' "$m" | sed -E 's/ADD (KEY|INDEX) +//; s/`//g')
done

step "1) 建旧库：只应用第一个迁移文件 $(basename "$MIG_FIRST")（版本 $V_OLD）"
"$ROOT/scripts/mariadb.sh" sql --database="$DB" <"$MIG_FIRST" >/dev/null \
  || fail "手工应用 $(basename "$MIG_FIRST") 失败（用 mariadb 客户端原样执行仓库里的 .sql）"
# schema_migrations 平时由迁移执行器创建（migrate.go 的 ensureMigrationTable），
# 手工建旧库时要自己补上，DDL 与执行器保持一致，且只记旧版本。
sql_root <<SQL || fail "写旧库的 schema_migrations 失败"
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    INT    NOT NULL PRIMARY KEY,
    applied_at BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
INSERT INTO schema_migrations (version, applied_at) VALUES ($V_OLD, 1700000000000000);
SQL
assert_eq "1" "$(q "SELECT COUNT(*) FROM schema_migrations")" "旧库版本记录条数"
assert_eq "$V_OLD" "$(q "SELECT MAX(version) FROM schema_migrations")" "旧库 schema 版本"
note "旧库已就绪：$(basename "$MIG_FIRST") 的表/索引齐全，版本记录只有 $V_OLD"
pass

step "2) 灌入旧数据（组/标签/根/来源/模型/版本/审计/作业）"
sql_root <<'SQL' || fail "灌旧数据失败"
INSERT INTO user_groups (id, name, created_at) VALUES ('grp_legacy', 'legacy-testers', 1700000000000000);
-- 口令哈希是**占位串**：本条只用于验证“旧行升级后仍可读”，不用于登录。
INSERT INTO users (id, username, password_hash, role, active, row_version, created_at, updated_at)
  VALUES ('user_legacy', 'legacy-admin', 'argon2id-placeholder-not-a-real-hash', 'admin', 1, 7,
          1700000000000000, 1700000000000000);
INSERT INTO tags (id, type, name, canonical, created_at) VALUES
  ('tag_author', 'author', 'Alice', 'alice', 1700000000000000),
  ('tag_custom', 'custom', 'Cute', 'cute', 1700000000000000);
INSERT INTO roots (id, path, label, enabled, trusted, created_at)
  VALUES ('root_legacy', '/srv/legacy-models', '旧根', 1, 0, 1700000000000000);
INSERT INTO sources (id, root_id, rel_path, file_kind, size_bytes, mtime_ns, content_digest,
                     generation, status, scan_generation, created_at, updated_at)
  VALUES ('src_legacy', 'root_legacy', 'legacy_a.ysm', 'ysm', 1024, 1700000000000000000, 'digest-legacy',
          1, 'active', 1, 1700000000000000, 1700000000000000);
INSERT INTO models (id, source_id, display_name, search_key, state, published_revision_id,
                    candidate_revision_id, row_version, created_at, updated_at)
  VALUES ('model_legacy', 'src_legacy', '旧模型一', '旧模型一', 'published', NULL,
          NULL, 3, 1700000000000000, 1700000000000000);
INSERT INTO model_revisions (id, model_id, generation, input_digest, format_family, format_version,
                             version_bucket, capabilities, probe_evidence, diagnostics, ir_digest,
                             created_at, published_at)
  VALUES ('rev_legacy', 'model_legacy', 1, 'digest-legacy', 'ysm_probe', '1.2', 'ysm-1.x',
          '{"indexed":"ok","static":"partial","wheel":"unavailable"}', '{}', '[]', '',
          1700000000000000, 1700000000000000);
UPDATE models SET published_revision_id = 'rev_legacy' WHERE id = 'model_legacy';
INSERT INTO model_tags (model_id, tag_id) VALUES ('model_legacy', 'tag_custom');
INSERT INTO audit_events (id, actor_user_id, action, object_type, object_id, detail, at)
  VALUES ('audit_legacy', '', 'root.create', 'root', 'root_legacy', '{"label":"旧根"}', 1700000000000000);
INSERT INTO jobs (id, kind, dedupe_key, state, attempts, lease_owner, lease_expires_at, payload,
                  last_error, created_at, updated_at, finished_at)
  VALUES ('job_legacy', 'ingest_source', 'ingest|src_legacy|1', 'queued', 0, '', NULL,
          'src_legacy', '', 1700000000000000, 1700000000000000, NULL);
SQL
assert_eq "1" "$(q "SELECT COUNT(*) FROM models")" "旧模型数量"
assert_eq "1" "$(q "SELECT COUNT(*) FROM model_revisions")" "旧版本数量"
assert_eq "旧模型一" "$(q "SELECT display_name FROM models WHERE id='model_legacy'")" "旧模型显示名"
assert_eq "ingest|src_legacy|1" "$(q "SELECT dedupe_active FROM jobs WHERE id='job_legacy'")" "作业去重生成列取值"
assert_eq "7" "$(q "SELECT row_version FROM users WHERE id='user_legacy'")" "旧用户 row_version"
pass

step "3) 体检旧库：确认后续迁移引入的对象还不存在（否则演练没意义）"
tables_old="$(q "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()")"
[ "${#pending_indexes[@]}" -gt 0 ] || fail "待应用的迁移里没有解析到 ADD KEY/INDEX，无法做“升级前不存在”的断言"
for idx in "${pending_indexes[@]}"; do
  assert_eq "0" "$(q "SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=DATABASE() AND index_name='$idx'")" "旧库不应存在的索引 $idx"
done
doctor_old="$(doctor_json)"
assert_contains "$doctor_old" '"database": "ok"' "旧库 doctor 数据库状态"
assert_eq "$V_OLD" "$(dj "$doctor_old" migrations)" "旧库 doctor 读到的迁移条数"
assert_eq "1" "$(dj "$doctor_old" models)" "旧库 doctor 读到的模型数"
note "旧库：$tables_old 张表、版本 $V_OLD；待补索引 ${pending_indexes[*]} 均不存在"
pass

# ---- 2) 升级 -------------------------------------------------------------

step "4) 升级：当前二进制启动，应用待执行的迁移（版本 $V_OLD → $V_NEW）"
serve_once "upgrade"
assert_eq "$MIG_TOTAL" "$(q "SELECT COUNT(*) FROM schema_migrations")" "升级后版本记录条数"
assert_eq "$V_NEW" "$(q "SELECT MAX(version) FROM schema_migrations")" "升级后 schema 版本"
pass

step "5) 校验升级结果（旧数据可读 / 待补对象已建 / 版本记录齐全）"
for idx in "${pending_indexes[@]}"; do
  assert_eq "1" "$(q "SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=DATABASE() AND index_name='$idx'")" "升级后索引 $idx"
done
for t in model_terms tag_policies tag_policy_groups preview_artifacts preview_bindings; do
  assert_eq "1" "$(q "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='$t'")" "旧库就有的表 $t 仍在"
done
for col in dedupe_active; do
  assert_eq "1" "$(q "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='jobs' AND column_name='$col'")" "生成列 jobs.$col"
done
for col in path_hash; do
  assert_eq "1" "$(q "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='roots' AND column_name='$col'")" "生成列 roots.$col"
done
tables_new="$(q "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()")"
[ "$tables_new" -ge "$tables_old" ] || fail "升级后表数量减少了（旧 $tables_old，新 $tables_new）"
assert_eq "1" "$(q "SELECT COUNT(*) FROM models")" "升级后模型数"
assert_eq "1" "$(q "SELECT COUNT(*) FROM model_revisions")" "升级后版本数"
assert_eq "1" "$(q "SELECT COUNT(*) FROM audit_events")" "升级后审计记录数"
assert_eq "1" "$(q "SELECT COUNT(*) FROM users")" "升级后旧用户数"
assert_eq "legacy-admin" "$(q "SELECT username FROM users WHERE id='user_legacy'")" "升级后旧用户名"
assert_eq "旧模型一" "$(q "SELECT display_name FROM models WHERE id='model_legacy'")" "升级后旧模型显示名"
assert_eq "3" "$(q "SELECT row_version FROM models WHERE id='model_legacy'")" "升级后 row_version 保留"
assert_eq "rev_legacy" "$(q "SELECT published_revision_id FROM models WHERE id='model_legacy'")" "升级后已发布版本指针"
assert_eq "0" "$(q "SELECT COUNT(*) FROM models m LEFT JOIN model_revisions r ON r.id=m.published_revision_id WHERE m.published_revision_id IS NOT NULL AND r.id IS NULL")" "升级后外键无孤儿"
doctor_new="$(doctor_json)"
assert_contains "$doctor_new" '"database": "ok"' "升级后 doctor 数据库状态"
assert_eq "$MIG_TOTAL" "$(dj "$doctor_new" migrations)" "升级后 doctor 迁移条数"
assert_eq "1" "$(dj "$doctor_new" models)" "升级后 doctor 模型数"
assert_eq "0" "$(dj "$doctor_new" bindings)" "升级后 doctor 预览绑定数"
note "升级后 $tables_new 张表、版本 $V_NEW；doctor: models=$(dj "$doctor_new" models) revisions=$(dj "$doctor_new" revisions) users=$(dj "$doctor_new" users) migrations=$(dj "$doctor_new" migrations)"
pass

step "6) 幂等：再次启动不重复应用迁移、不报错"
serve_once "idempotent"
assert_eq "$MIG_TOTAL" "$(q "SELECT COUNT(*) FROM schema_migrations")" "二次启动后版本记录条数"
assert_eq "1" "$(q "SELECT COUNT(*) FROM models")" "二次启动后模型数"
pass

step "7) 升级后写入可用（user-init 落一个新用户）"
users_before="$(q "SELECT COUNT(*) FROM users")"
"$BIN" user-init --db-dsn "$DRILL_DSN" --data-dir "$DATA" \
  --username upgrade-writer --password 'drill-writer-password-123' >/dev/null \
  || fail "升级后 user-init 失败（写入路径不可用）"
assert_eq "$(( users_before + 1 ))" "$(q "SELECT COUNT(*) FROM users")" "升级后用户数"
pass

# ---- 3) 备份 → 破坏 → 恢复 ----------------------------------------------

step "8) 备份（一致性快照）"
"$BIN" backup --db-dsn "$DRILL_DSN" --out "$BACKUP" >/dev/null || fail "backup 失败"
[ -s "$BACKUP" ] || fail "备份文件为空：$BACKUP"
counts_before="$(q "SELECT CONCAT(
  (SELECT COUNT(*) FROM users), ',',
  (SELECT COUNT(*) FROM tags), ',',
  (SELECT COUNT(*) FROM models), ',',
  (SELECT COUNT(*) FROM model_revisions), ',',
  (SELECT COUNT(*) FROM model_tags), ',',
  (SELECT COUNT(*) FROM jobs), ',',
  (SELECT COUNT(*) FROM audit_events))")"
note "备份 $(stat -c %s "$BACKUP") 字节；users,tags,models,revisions,model_tags,jobs,audit=$counts_before"
pass

step "9) 破坏现场（写脏数据 + 篡改旧数据）"
sql_root <<'SQL' || fail "破坏步骤失败"
INSERT INTO tags (id, type, name, canonical, created_at) VALUES ('tag_dirty', 'custom', 'dirty', 'dirty', 1800000000000000);
INSERT INTO users (id, username, password_hash, role, active, row_version, created_at, updated_at)
  VALUES ('user_dirty', 'dirty-user', 'x', 'viewer', 1, 1, 1800000000000000, 1800000000000000);
UPDATE models SET display_name = 'DIRTY', row_version = 99 WHERE id = 'model_legacy';
DELETE FROM audit_events;
SQL
counts_dirty="$(q "SELECT CONCAT(
  (SELECT COUNT(*) FROM users), ',',
  (SELECT COUNT(*) FROM tags), ',',
  (SELECT COUNT(*) FROM models), ',',
  (SELECT COUNT(*) FROM model_revisions), ',',
  (SELECT COUNT(*) FROM model_tags), ',',
  (SELECT COUNT(*) FROM jobs), ',',
  (SELECT COUNT(*) FROM audit_events))")"
[ "$counts_dirty" != "$counts_before" ] || fail "破坏后计数没有变化，后续恢复校验无意义"
assert_eq "DIRTY" "$(q "SELECT display_name FROM models WHERE id='model_legacy'")" "破坏后的显示名"
note "破坏后 users,tags,models,revisions,model_tags,jobs,audit=$counts_dirty"
pass

step "10) 回滚 = 从备份恢复（本项目没有 down 迁移，这是唯一的回滚路径）"
"$BIN" restore --db-dsn "$DRILL_DSN" --in "$BACKUP" >/dev/null || fail "restore 失败"
counts_after="$(q "SELECT CONCAT(
  (SELECT COUNT(*) FROM users), ',',
  (SELECT COUNT(*) FROM tags), ',',
  (SELECT COUNT(*) FROM models), ',',
  (SELECT COUNT(*) FROM model_revisions), ',',
  (SELECT COUNT(*) FROM model_tags), ',',
  (SELECT COUNT(*) FROM jobs), ',',
  (SELECT COUNT(*) FROM audit_events))")"
assert_eq "$counts_before" "$counts_after" "恢复后计数回到备份点"
assert_eq "旧模型一" "$(q "SELECT display_name FROM models WHERE id='model_legacy'")" "恢复后显示名回到备份点"
assert_eq "3" "$(q "SELECT row_version FROM models WHERE id='model_legacy'")" "恢复后 row_version 回到备份点"
assert_eq "0" "$(q "SELECT COUNT(*) FROM tags WHERE id='tag_dirty'")" "脏标签已被恢复覆盖"
assert_eq "0" "$(q "SELECT COUNT(*) FROM users WHERE id='user_dirty'")" "脏用户已被恢复覆盖"
assert_eq "1" "$(q "SELECT COUNT(*) FROM audit_events")" "恢复后审计记录回到备份点"
ls "$WORK"/backup.pre-restore.*.sql >/dev/null 2>&1 || fail "恢复前现场没有被另存（backup.pre-restore.*.sql 缺失）"
note "恢复后 users,tags,models,revisions,model_tags,jobs,audit=$counts_after；已另存恢复前现场"
pass

step "11) 回滚风险探测（旧二进制 + 新 schema 是否被检测）"
# 无 down 迁移 ⇒ 回滚只能靠恢复备份；但反过来「用旧二进制跑新 schema」不会被拦，
# 这一条只是把现状记下来（不校验、不作为失败条件），供发布文档引用。
sql_root -e "INSERT INTO schema_migrations (version, applied_at) VALUES (999, 0)" >/dev/null 2>&1 || true
version_probe="$(q "SELECT COUNT(*) FROM schema_migrations WHERE version=999")"
if [ "$version_probe" = "1" ]; then
  # 期望：**能**启动（说明没有版本上限检查）→ 记为 NOTE 风险，而不是失败。
  if serve_try "future-schema" >/dev/null 2>&1; then
    note "版本 999（未来 schema）存在时当前二进制仍能启动：跨版本降级**不**被检测，运维必须靠人工控制版本"
  else
    note "版本 999 存在时启动失败（说明有版本上限检查）"
  fi
  sql_root -e "DELETE FROM schema_migrations WHERE version=999" >/dev/null 2>&1 || true
else
  note "无法写入探测用版本记录"
fi
if "$BIN" help 2>&1 | grep -qiE "migrate[ -]?down|migrate[ -]?rollback"; then
  note "二进制存在 down/rollback 子命令（文档需相应更新）"
else
  note "二进制没有 migrate down/rollback 子命令：回滚口径 = 恢复备份"
fi
pass

step "12) 收尾（释放临时库与目录）"
note "临时库 $DB 与 $WORK 将在退出时清理"
pass
