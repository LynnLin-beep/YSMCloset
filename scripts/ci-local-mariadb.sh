#!/usr/bin/env bash
# CI 前置：确保本机 MariaDB 在跑、库已建，并导出测试用 DSN。
# 用法：. scripts/ci-local-mariadb.sh   （要 source，才能把变量带到后续命令）
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if ! "$ROOT/scripts/mariadb.sh" status >/dev/null 2>&1; then
  echo "ci: 启动 MariaDB"
  "$ROOT/scripts/mariadb.sh" start
fi
"$ROOT/scripts/mariadb.sh" initdb >/dev/null

SOCK="$ROOT/.toolchain/mariadb/run/mysqld.sock"
export YSMCLOSET_DB_DSN="ysmcloset:ysmcloset@unix($SOCK)/ysmcloset?parseTime=false&loc=UTC&charset=utf8mb4&collation=utf8mb4_bin&multiStatements=true"
export YSMCLOSET_DB_ADMIN_DSN="root@unix($SOCK)/?multiStatements=true"
echo "ci: MariaDB ready"
echo "    YSMCLOSET_DB_DSN=$YSMCLOSET_DB_DSN"
echo "    YSMCLOSET_DB_ADMIN_DSN=$YSMCLOSET_DB_ADMIN_DSN"
