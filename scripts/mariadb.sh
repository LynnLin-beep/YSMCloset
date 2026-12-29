#!/usr/bin/env bash
# 本仓库自用 MariaDB 的启停与 SQL 入口。
#
# 用法：
#   scripts/mariadb.sh start     启动（幂等）
#   scripts/mariadb.sh stop      停止
#   scripts/mariadb.sh status    是否在跑
#   scripts/mariadb.sh initdb    建库建用户（幂等；首次 start 后执行一次）
#   scripts/mariadb.sh sql ...   以 root 身份执行 SQL（参数透传给 mariadb 客户端）
#   scripts/mariadb.sh reset     删除数据目录并重建（仅测试用）
#   scripts/mariadb.sh dsn       打印 Go 用的 DSN
#
# 只使用 unix socket + --skip-networking：单实例场景不暴露 TCP 端口。
#
# 注意：Debian 的 mariadb-client-core 里**没有** mariadb-admin，
# 因此存活探测用 pid 文件 + socket + 客户端查询三重判断，停止用 SQL SHUTDOWN。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PREFIX="$ROOT/.toolchain/mariadb"
ROOTDIR="$PREFIX/root"
DATA="$PREFIX/data"
RUN="$PREFIX/run"
SOCK="$RUN/mysqld.sock"
PID="$RUN/mysqld.pid"
ERRLOG="$RUN/error.log"

CLIENT="$ROOTDIR/usr/bin/mariadb"
DAEMON="$ROOTDIR/usr/sbin/mariadbd"

DB_NAME="${YSMCLOSET_DB_NAME:-ysmcloset}"
DB_USER="${YSMCLOSET_DB_USER:-ysmcloset}"
DB_PASS="${YSMCLOSET_DB_PASS:-ysmcloset}"

export LD_LIBRARY_PATH="$ROOTDIR/usr/lib/x86_64-linux-gnu:$ROOTDIR/lib/x86_64-linux-gnu"

require_install() {
  if [ ! -x "$DAEMON" ]; then
    echo "mariadb: 尚未安装，先跑 scripts/bootstrap-mariadb.sh" >&2
    exit 1
  fi
}

# pid_alive：pid 文件存在且进程仍在（且确实是 mariadbd）。
pid_alive() {
  [ -f "$PID" ] || return 1
  local p
  p="$(cat "$PID" 2>/dev/null || true)"
  [ -n "$p" ] || return 1
  kill -0 "$p" 2>/dev/null || return 1
  local cmd
  cmd="$(tr '\0' '\n' < "/proc/$p/cmdline" 2>/dev/null | head -1 || true)"
  case "$cmd" in
    */mariadbd|*/mysqld) return 0 ;;
    *) return 1 ;;
  esac
}

# queryable：能真的连上并查询（pid 活着但正在启动时可能还不行）。
queryable() {
  [ -S "$SOCK" ] || return 1
  "$CLIENT" --no-defaults -S "$SOCK" -u root -N -B -e "SELECT 1" >/dev/null 2>&1
}

start() {
  require_install
  mkdir -p "$RUN" "$PREFIX/tmp"
  if pid_alive; then
    echo "mariadb: 已在运行（pid $(cat "$PID")）"
    return 0
  fi
  # 只有确认没有活进程时才清理陈旧 socket/pid。
  rm -f "$SOCK" "$PID"
  "$DAEMON" \
    --no-defaults \
    --basedir="$ROOTDIR/usr" \
    --datadir="$DATA" \
    --socket="$SOCK" \
    --pid-file="$PID" \
    --skip-networking \
    --tmpdir="$PREFIX/tmp" \
    --innodb-buffer-pool-size="${YSMCLOSET_INNODB_BUFFER_POOL:-128M}" \
    --character-set-server=utf8mb4 \
    --collation-server=utf8mb4_bin \
    --log-error="$ERRLOG" \
    >/dev/null 2>&1 &

  for _ in $(seq 1 80); do
    if queryable; then
      echo "mariadb: 已启动（$SOCK）"
      return 0
    fi
    sleep 0.25
  done
  echo "mariadb: 启动失败，末尾日志：" >&2
  tail -20 "$ERRLOG" >&2 || true
  return 1
}

stop() {
  require_install
  if ! pid_alive; then
    echo "mariadb: 未在运行"
    return 0
  fi
  if queryable; then
    "$CLIENT" --no-defaults -S "$SOCK" -u root -e "SHUTDOWN" >/dev/null 2>&1 || true
  fi
  for _ in $(seq 1 80); do
    if ! pid_alive; then
      echo "mariadb: 已停止"
      rm -f "$SOCK"
      return 0
    fi
    sleep 0.25
  done
  echo "mariadb: 平滑停止超时，发 SIGTERM" >&2
  kill "$(cat "$PID")" 2>/dev/null || true
  sleep 2
  pid_alive && { echo "mariadb: 仍在运行，请手工检查" >&2; return 1; }
  echo "mariadb: 已停止"
}

status() {
  require_install
  if queryable; then
    "$CLIENT" --no-defaults -S "$SOCK" -u root -N -B -e "SELECT CONCAT('mariadb: running ', VERSION())"
    return 0
  fi
  if pid_alive; then
    echo "mariadb: pid 存活但尚不可查询（启动中）"
    return 1
  fi
  echo "mariadb: stopped"
  return 1
}

initdb() {
  require_install
  if ! queryable; then
    start
  fi
  "$CLIENT" --no-defaults -S "$SOCK" -u root <<SQL
CREATE DATABASE IF NOT EXISTS \`$DB_NAME\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER IF NOT EXISTS '$DB_USER'@'localhost' IDENTIFIED BY '$DB_PASS';
GRANT ALL PRIVILEGES ON \`$DB_NAME\`.* TO '$DB_USER'@'localhost';
FLUSH PRIVILEGES;
SELECT CONCAT('mariadb: database $DB_NAME ready') AS status;
SQL
}

sql() {
  require_install
  if ! queryable; then
    start
  fi
  exec "$CLIENT" --no-defaults -S "$SOCK" -u root "$@"
}

reset() {
  require_install
  stop || true
  rm -rf "$DATA" "$RUN"
  mkdir -p "$DATA" "$RUN" "$PREFIX/tmp"
  "$ROOTDIR/usr/bin/mariadb-install-db" \
    --no-defaults --basedir="$ROOTDIR/usr" --datadir="$DATA" \
    --auth-root-authentication-method=normal --skip-test-db >/dev/null
  echo "mariadb: 数据目录已重建"
}

dsn() {
  printf '%s:%s@unix(%s)/%s?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true\n' \
    "$DB_USER" "$DB_PASS" "$SOCK" "$DB_NAME"
}

# testdb <name>：用 root 创建临时测试库并打印该库的 DSN（供自动化测试用）。
testdb() {
  local name="${1:-}"
  if [ -z "$name" ]; then
    echo "用法: scripts/mariadb.sh testdb <database-name>" >&2
    return 2
  fi
  require_install
  if ! queryable; then
    start
  fi
  "$CLIENT" --no-defaults -S "$SOCK" -u root -e "DROP DATABASE IF EXISTS \`$name\`; CREATE DATABASE \`$name\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin; GRANT ALL PRIVILEGES ON \`$name\`.* TO '$DB_USER'@'localhost'; FLUSH PRIVILEGES;"
  printf '%s:%s@unix(%s)/%s?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true\n' \
    "$DB_USER" "$DB_PASS" "$SOCK" "$name"
}

case "${1:-}" in
  start) start ;;
  stop) stop ;;
  status) status ;;
  initdb) initdb ;;
  sql) shift || true; sql "$@" ;;
  reset) reset ;;
  dsn) dsn ;;
  testdb) shift || true; testdb "$@" ;;
  *) sed -n '2,16p' "$0"; exit 2 ;;
esac
