#!/usr/bin/env bash
# 安装并初始化本仓库自用的 MariaDB（Debian 包解压方案，无需 root、不碰系统目录）。
#
# 为什么不用官方 375MB 二进制 tarball：本机到 archive.mariadb.org 只有 ~40KB/s，
# 而 Debian 镜像可达 ~15MB/s；mariadbd 只依赖少量运行库，dpkg-deb -x 解压即可。
# 版本固定为 Debian 12 (bookworm) 的 mariadb 10.11.18。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MIRROR="${DEBIAN_MIRROR:-https://mirrors.aliyun.com/debian}"
SUITE="${DEBIAN_SUITE:-bookworm}"
PREFIX="$ROOT/.toolchain/mariadb"
DL="$ROOT/.toolchain/dl"
ROOTDIR="$PREFIX/root"
DATA="$PREFIX/data"

# 运行期依赖：mariadbd + 客户端 + 运行库。
# mariadb-server 只取其中的脚本与 system tables（galera 不启用，故不单独装）。
PKGS=(
  mariadb-server-core mariadb-server mariadb-client-core mariadb-client mariadb-common mysql-common
  libaio1 libnuma1 libpcre2-8-0 liburing2 libedit2 libncurses6 libtinfo6 libmariadb3 libcrypt1 libssl3
)

# mariadb_lib_path 输出运行所需的 LD_LIBRARY_PATH（注意 Debian 把 libncurses 放在 /lib）。
mariadb_lib_path() {
  printf '%s:%s' "$ROOTDIR/usr/lib/x86_64-linux-gnu" "$ROOTDIR/lib/x86_64-linux-gnu"
}

fetch_index() {
  local arch="$1" out="$DL/Packages-$arch.txt"
  if [ ! -s "$out" ]; then
    echo "mariadb: 获取 $arch 包索引"
    curl -fsSL "$MIRROR/dists/$SUITE/main/binary-$arch/Packages.gz" -o "$DL/Packages-$arch.gz"
    gzip -dc "$DL/Packages-$arch.gz" > "$out"
  fi
}

deb_filename() {
  awk -v pkg="$1" '/^Package: /{cur=$2} cur==pkg && /^Filename: /{print $2; exit}' \
    "$DL/Packages-amd64.txt" "$DL/Packages-all.txt"
}

if [ -x "$ROOTDIR/usr/sbin/mariadbd" ] && [ -d "$DATA/mysql" ]; then
  echo "mariadb: 已安装并初始化，跳过（删掉 $PREFIX 可重装）"
  exit 0
fi

mkdir -p "$DL"
fetch_index amd64
fetch_index all

echo "mariadb: 下载运行期包"
mkdir -p "$DL/debs"
for p in "${PKGS[@]}"; do
  f="$(deb_filename "$p")"
  if [ -z "$f" ]; then
    echo "mariadb: 索引里找不到包 $p" >&2
    exit 1
  fi
  n="$(basename "$f")"
  if [ ! -s "$DL/debs/$n" ]; then
    curl -fsSL "$MIRROR/$f" -o "$DL/debs/$n"
  fi
done

echo "mariadb: 解压到 $ROOTDIR"
rm -rf "$ROOTDIR"
mkdir -p "$ROOTDIR"
for d in "$DL"/debs/*.deb; do
  dpkg-deb -x "$d" "$ROOTDIR"
done

echo "mariadb: 初始化数据目录"
mkdir -p "$DATA" "$PREFIX/run" "$PREFIX/tmp"
LD_LIBRARY_PATH="$(mariadb_lib_path)" \
  "$ROOTDIR/usr/bin/mariadb-install-db" \
  --no-defaults --basedir="$ROOTDIR/usr" --datadir="$DATA" \
  --auth-root-authentication-method=normal --skip-test-db >/dev/null

echo "mariadb: 完成。用 scripts/mariadb.sh start 启动，scripts/mariadb.sh initdb 建库建用户。"
