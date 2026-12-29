#!/usr/bin/env bash
# 安装 chrome-headless-shell（真浏览器，用于 WebGL 验收）到本仓库工具目录。
#
# 为什么自己装：本机没有浏览器、没有 root、也没有 apt 列表。
# 思路与 MariaDB 一致——从 Debian 镜像取 .deb 解压到 .toolchain，用 LD_LIBRARY_PATH 兜住依赖；
# 缺失的 .so 通过 Debian 的 Contents 索引反查提供它的包，循环补齐（最多 4 轮）。
#
# 产物：
#   .toolchain/chrome/ext/chrome-headless-shell-linux64/chrome-headless-shell
#   .toolchain/chrome/root/...   解压出来的运行库
#   scripts/chrome-env.sh        由本脚本生成，source 后可直接用 chrome 命令
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MIRROR="${DEBIAN_MIRROR:-https://mirrors.aliyun.com/debian}"
SUITE="${DEBIAN_SUITE:-bookworm}"
CHROME_DIR="$ROOT/.toolchain/chrome"
DL="$ROOT/.toolchain/dl"
EXT="$CHROME_DIR/ext"
LIBROOT="$CHROME_DIR/root"
VERSIONS_URL="https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions.json"
CDN="https://storage.googleapis.com/chrome-for-testing-public"

FORCE=0
[ "${1:-}" = "--force" ] && FORCE=1

mkdir -p "$CHROME_DIR" "$DL" "$LIBROOT" "$DL/debs"

# ---------- 0) Go 解压器（本机没有 unzip 工具） ----------
helper="$ROOT/.toolchain/tools/unzip"
mkdir -p "$helper"
if [ ! -f "$helper/main.go" ]; then
  cat > "$helper/main.go" <<'GOEOF'
package main

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: unzip <zip> <dest>")
		os.Exit(2)
	}
	r, err := zip.OpenReader(os.Args[1])
	if err != nil {
		panic(err)
	}
	defer r.Close()
	root := filepath.Clean(os.Args[2])
	for _, f := range r.File {
		dest := filepath.Clean(filepath.Join(root, f.Name))
		if !strings.HasPrefix(dest, root+string(os.PathSeparator)) && dest != root {
			panic("zip slip: " + f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				panic(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			panic(err)
		}
		rc, err := f.Open()
		if err != nil {
			panic(err)
		}
		w, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode().Perm())
		if err != nil {
			panic(err)
		}
		if _, err := io.Copy(w, rc); err != nil {
			panic(err)
		}
		_ = rc.Close()
		_ = w.Close()
	}
	fmt.Println("unzip: extracted", len(r.File), "entries")
}
GOEOF
  printf 'module unzip.local/unzip\n\ngo 1.26.11\n' > "$helper/go.mod"
fi

unzip_tool() {
  ( cd "$helper" && go run . "$1" "$2" )
}

# ---------- 1) 下载并解压 chrome-headless-shell ----------
chrome_bin="$EXT/chrome-headless-shell-linux64/chrome-headless-shell"
if [ "$FORCE" = "0" ] && [ -x "$chrome_bin" ]; then
  echo "chrome: 二进制已存在"
else
  version="$(curl -fsSL "$VERSIONS_URL" | sed -n 's/.*"Stable":{"channel":"Stable","version":"\([^"]*\)".*/\1/p' | head -1)"
  [ -n "$version" ] || { echo "chrome: 无法解析最新稳定版本" >&2; exit 1; }
  echo "chrome: 下载 chrome-headless-shell $version"
  zip="$DL/chrome-headless-shell-$version.zip"
  [ -s "$zip" ] || curl -fsSL -o "$zip" "$CDN/$version/linux64/chrome-headless-shell-linux64.zip"
  unzip_tool "$zip" "$EXT"
fi

# ---------- 2) 反查并补齐运行库 ----------
contents="$DL/Contents-amd64.txt"
if [ ! -s "$contents" ]; then
  echo "chrome: 获取 Debian Contents 索引（反查 .so 所属包，约 40MB）"
  curl -fsSL "$MIRROR/dists/$SUITE/main/Contents-amd64.gz" -o "$DL/Contents-amd64.gz"
  gzip -dc "$DL/Contents-amd64.gz" > "$contents"
fi
packages_index="$DL/Packages-amd64.txt"
if [ ! -s "$packages_index" ]; then
  curl -fsSL "$MIRROR/dists/$SUITE/main/binary-amd64/Packages.gz" -o "$DL/Packages-amd64.gz"
  gzip -dc "$DL/Packages-amd64.gz" > "$packages_index"
fi
packages_all="$DL/Packages-all.txt"
if [ ! -s "$packages_all" ]; then
  curl -fsSL "$MIRROR/dists/$SUITE/main/binary-all/Packages.gz" -o "$DL/Packages-all.gz"
  gzip -dc "$DL/Packages-all.gz" > "$packages_all"
fi

lib_path() { printf "%s:%s" "$LIBROOT/usr/lib/x86_64-linux-gnu" "$LIBROOT/lib/x86_64-linux-gnu"; }

missing_libs() {
  LD_LIBRARY_PATH="$(lib_path)" ldd "$chrome_bin" 2>/dev/null | awk '/not found/{print $1}' | sort -u
}

# resolve_package 反查提供某个 .so 的 Debian 包。
#
# Contents 里同一文件可能由多个包提供（例如 libnss3.so 也被 firefox-esr 打包），
# 直接取第一行会拉到 firefox-esr（几十 MB 且版本漂移）。优先选「名字里含该库词干」的 lib* 包。
resolve_package() {
  local so="$1" stem
  stem="$(printf '%s' "$so" | sed 's/\.so.*$//' | tr '[:upper:]' '[:lower:]')"
  awk -v so="$so" -v stem="$stem" '
    $1 ~ ("(^|/)" so "$") {
      n = split($2, parts, "/")
      print parts[n]
    }' "$contents" | sort -u | awk -v stem="$stem" '
      { cands[NR] = $0 }
      END {
        for (i = 1; i <= NR; i++) {
          lc = tolower(cands[i])
          if (lc ~ /^lib/ && index(lc, stem) > 0) { print cands[i]; exit }
        }
        for (i = 1; i <= NR; i++) if (tolower(cands[i]) ~ /^lib/) { print cands[i]; exit }
        if (NR > 0) print cands[1]
      }'
}

for round in 1 2 3 4; do
  mapfile -t libs < <(missing_libs)
  if [ "${#libs[@]}" -eq 0 ]; then
    echo "chrome: 运行库齐全（第 $round 轮）"
    break
  fi
  echo "chrome: 第 $round 轮，缺 ${#libs[@]} 个库"
  mapfile -t pkgs < <(for so in "${libs[@]}"; do resolve_package "$so"; done | sort -u)
  if [ "${#pkgs[@]}" -eq 0 ]; then
    echo "chrome: 无法反查下列库所属包：${libs[*]}" >&2
    exit 1
  fi
  for pkg in "${pkgs[@]}"; do
    f="$(awk -v p="$pkg" '/^Package: /{cur=$2} cur==p && /^Filename: /{print $2; exit}' "$packages_index" "$packages_all")"
    [ -n "$f" ] || { echo "chrome: 索引里找不到包 $pkg" >&2; exit 1; }
    deb="$DL/debs/$(basename "$f")"
    [ -s "$deb" ] || curl -fsSL "$MIRROR/$f" -o "$deb"
    dpkg-deb -x "$deb" "$LIBROOT"
    echo "  + $pkg"
  done
done

if [ -n "$(missing_libs)" ]; then
  echo "chrome: 仍有缺失：$(missing_libs | tr '\n' ' ')" >&2
  exit 1
fi

cat > "$ROOT/scripts/chrome-env.sh" <<'ENVEOF'
#!/usr/bin/env bash
# 由 scripts/install-chrome.sh 生成：把仓库内 Chrome 与其运行库放进当前 shell。
# 用法：. scripts/chrome-env.sh && chrome --version
YSMCLOSET_CHROME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.toolchain/chrome"
export YSMCLOSET_CHROME_BIN="$YSMCLOSET_CHROME_ROOT/ext/chrome-headless-shell-linux64/chrome-headless-shell"
export LD_LIBRARY_PATH="$YSMCLOSET_CHROME_ROOT/root/usr/lib/x86_64-linux-gnu:$YSMCLOSET_CHROME_ROOT/root/lib/x86_64-linux-gnu:${LD_LIBRARY_PATH:-}"
chrome() { "$YSMCLOSET_CHROME_BIN" "$@"; }
ENVEOF
chmod +x "$ROOT/scripts/chrome-env.sh"

echo "chrome: 安装完成"
LD_LIBRARY_PATH="$(lib_path)" "$chrome_bin" --version || true
