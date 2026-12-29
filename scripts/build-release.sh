#!/usr/bin/env bash
# 产出发行物：前端构建 → 三目标交叉编译 → 打包（tar.gz / zip）→ 校验和 + 版本信息。
#
# 用法：
#   scripts/build-release.sh              # 版本号取 git describe（无 tag 时用短 commit）
#   VERSION=0.1.0 scripts/build-release.sh
#   OUT_DIR=/var/tmp/rel scripts/build-release.sh
#
# 退出码：0 = 全部步骤通过；非 0 = 失败（错误信息里带步骤名）。
#
# 产物（默认 $ROOT/dist/release/）：
#   ysmcloset-<version>-linux-amd64.tar.gz
#   ysmcloset-<version>-linux-arm64.tar.gz
#   ysmcloset-<version>-windows-amd64.zip
#   SHA256SUMS
#   VERSION.txt            （同时打进每个压缩包）
#
# 说明：
#   * 本机**没有** zip 工具（无 zip / 7z / python3），所以 Windows 的 .zip 用一个
#     现场编译的 20 行 Go 小程序（archive/zip，纯标准库）生成；脚本末尾会回读归档校验条目。
#   * 前端默认走 `pnpm -C web build`；该命令在本仓库会因 pnpm 的
#     ERR_PNPM_IGNORED_BUILDS 检查失败（详见 docs/operations/deployment.md「已知问题」），
#     失败时自动退到等价的显式调用（tsc + vite），并打印 NOTE。
#   * 只读使用 git（rev-parse / log / describe），不做任何写操作。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
. scripts/env.sh

STEP="启动"
step() { STEP="$1"; printf '\n\033[1m== %s ==\033[0m\n' "$STEP"; }
fail() { printf '\033[31mFAIL\033[0m %s: %s\n' "$STEP" "$*" >&2; exit 1; }
note() { printf '   NOTE %s\n' "$*"; }
ok()   { printf '   \033[32mPASS\033[0m %s\n' "$*"; }

VERSION="${VERSION:-}"
OUT_DIR="${OUT_DIR:-$ROOT/dist/release}"
TARGETS=("linux/amd64" "windows/amd64" "linux/arm64")

# ---- 0) 前置与版本信息 ----------------------------------------------------

step "0) 收集版本信息"
command -v go >/dev/null 2>&1 || fail "找不到 go（先 . scripts/env.sh）"
command -v sha256sum >/dev/null 2>&1 || fail "找不到 sha256sum"
command -v tar >/dev/null 2>&1 || fail "找不到 tar"

if [ -z "$VERSION" ]; then
  VERSION="$(git describe --tags --always --dirty 2>/dev/null || true)"
  [ -n "$VERSION" ] || VERSION="dev"
fi
COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
COMMIT_DATE="$(git log -1 --format=%cI 2>/dev/null || echo unknown)"
BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
GO_VERSION="$(go version | awk '{print $3}')"
SAFE_VERSION="$(printf '%s' "$VERSION" | tr '/ ' '--')"

WORK="$(mktemp -d "$TMPDIR/ysmcloset-release.XXXXXX" 2>/dev/null || mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$OUT_DIR"

# 迁移清单（动态）：VERSION.txt 里的 schema 版本不要写死，否则新增迁移后立刻失真。
MIG_DIR="$ROOT/internal/persistence/mariadb/migrations"
MIG_LIST="$(find "$MIG_DIR" -maxdepth 1 -name '[0-9]*.sql' | sort)"
MIG_COUNT="$(printf '%s\n' "$MIG_LIST" | grep -c . || true)"
MIG_VER="$(printf '%s\n' "$MIG_LIST" | tail -1 | xargs -r basename | cut -d_ -f1 | sed 's/^0*//')"
[ -n "$MIG_VER" ] || MIG_VER=unknown

note "version=$VERSION commit=$COMMIT go=$GO_VERSION"
note "out=$OUT_DIR"

# ---- 1) 前端构建 ----------------------------------------------------------

step "1) 前端构建（web/dist）"
if [ ! -d web/node_modules ]; then
  note "web/node_modules 不存在，先安装依赖"
  pnpm -C web install --frozen-lockfile --ignore-scripts || fail "pnpm install 失败"
fi
web_via="pnpm run build"
if ! pnpm -C web build >"$WORK/web-build.log" 2>&1; then
  note "pnpm -C web build 失败（见下），退回显式 tsc + vite 调用"
  sed -n '1,6p' "$WORK/web-build.log" | sed 's/^/        /'
  web_via="tsc + vite（显式调用）"
  ( cd web && node node_modules/typescript/bin/tsc -p tsconfig.json --noEmit \
      && node node_modules/vite/bin/vite.js build ) >"$WORK/web-build2.log" 2>&1 \
    || { tail -20 "$WORK/web-build2.log" >&2; fail "前端构建失败（tsc/vite）"; }
fi
[ -f web/dist/index.html ] || fail "web/dist/index.html 未生成"
web_files="$(find web/dist -type f | wc -l | tr -d ' ')"
ok "前端构建通过（$web_via），web/dist 共 $web_files 个文件"

# ---- 2) 三目标交叉编译 ----------------------------------------------------

step "2) 交叉编译（linux/amd64、windows/amd64、linux/arm64）"
STAGE="$WORK/stage"
mkdir -p "$STAGE"
for target in "${TARGETS[@]}"; do
  goos="${target%/*}"
  goarch="${target#*/}"
  suffix=""
  [ "$goos" = "windows" ] && suffix=".exe"
  dir="$STAGE/ysmcloset-$SAFE_VERSION-$goos-$goarch"
  mkdir -p "$dir/bin"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
      -o "$dir/bin/ysmcloset$suffix" ./cmd/ysmcloset \
    || fail "编译 ysmcloset ($target) 失败"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w" \
      -o "$dir/bin/ysmcloset-worker$suffix" ./cmd/ysmcloset-worker \
    || fail "编译 ysmcloset-worker ($target) 失败"
  ok "$target：$(stat -c %s "$dir/bin/ysmcloset$suffix") + $(stat -c %s "$dir/bin/ysmcloset-worker$suffix") 字节"
done

# ---- 3) 组装发布目录树 ----------------------------------------------------

step "3) 组装发布目录树（bin/ web/ docs/ packaging/ VERSION.txt）"
for target in "${TARGETS[@]}"; do
  goos="${target%/*}"
  goarch="${target#*/}"
  dir="$STAGE/ysmcloset-$SAFE_VERSION-$goos-$goarch"
  cp -R web/dist "$dir/web"
  install -d "$dir/docs/operations"
  for f in docs/operations/deployment.md docs/operations/runbook.md README.md; do
    [ -f "$f" ] && install -m 0644 "$f" "$dir/$f"
  done
  # 部署物料随包带走：systemd 单元、compose/Dockerfile、Windows 说明。
  install -d "$dir/packaging"
  cp -R packaging/. "$dir/packaging/"
  cat >"$dir/VERSION.txt" <<TXT
version:      $VERSION
commit:       $COMMIT
commit_date:  $COMMIT_DATE
build_time:   $BUILD_TIME
go:           $GO_VERSION
target:       $goos/$goarch
web_build:    $web_via
storage:      MariaDB 10.11+（schema 迁移 ${MIG_COUNT} 个，当前版本 ${MIG_VER}；SQLite 为可选备选后端）
verified:     linux/amd64（本机 x64 实测：构建、打包、解包后执行 ysmcloset version）
unverified:   windows/amd64（仅交叉编译，未在 Windows 11 x64 实机运行）
              linux/arm64（仅交叉编译，未在 arm64 机器运行）
TXT
done
ok "目录树就绪：$(ls "$STAGE" | tr '\n' ' ')"

# ---- 4) zip 工具（本机没有 zip 命令）--------------------------------------

step "4) 准备 zip 打包器（Go 标准库 archive/zip）"
ZIPTOOL="$WORK/ziptool/ziptool"
if command -v zip >/dev/null 2>&1; then
  ok "系统自带 zip 命令，直接使用"
  ZIPTOOL=""
else
  mkdir -p "$WORK/ziptool"
  cat >"$WORK/ziptool/main.go" <<'GO'
// 最小 zip 打包器：本环境没有 zip/7z/python3，用标准库 archive/zip 生成 .zip。
// 用法：ziptool -d <dir> -o <out.zip>   打包
//       ziptool -l <in.zip>             列出条目（回读校验）
package main

import (
	"archive/zip"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	out := flag.String("o", "", "output zip")
	dir := flag.String("d", "", "directory to pack (entries are relative to it)")
	list := flag.String("l", "", "list entries of a zip and exit")
	flag.Parse()

	if *list != "" {
		r, err := zip.OpenReader(*list)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open:", err)
			os.Exit(1)
		}
		defer r.Close()
		var total uint64
		for _, f := range r.File {
			total += f.UncompressedSize64
			fmt.Printf("%10d  %s\n", f.UncompressedSize64, f.Name)
		}
		fmt.Printf("%d entries, %d bytes uncompressed\n", len(r.File), total)
		return
	}
	if *out == "" || *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: ziptool -d <dir> -o <out.zip> | ziptool -l <zip>")
		os.Exit(2)
	}
	f, err := os.Create(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "create:", err)
		os.Exit(1)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	base := filepath.Clean(*dir)
	err = filepath.Walk(base, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			// 目录条目以 / 结尾，保证解包工具能建出空目录
			_, err = zw.Create(rel + "/")
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = rel
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		if !strings.HasSuffix(rel, "/") {
			if _, err := io.Copy(w, src); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "pack:", err)
		os.Exit(1)
	}
	if err := zw.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "close:", err)
		os.Exit(1)
	}
}
GO
  ( cd "$WORK/ziptool" && printf 'module ziptool\n\ngo 1.21\n' >go.mod && go build -o ziptool . ) \
    || fail "编译 zip 打包器失败"
  ok "zip 打包器已就绪（$("$ZIPTOOL" 2>&1 | head -1 || true)）"
fi

# ---- 5) 打包 --------------------------------------------------------------

step "5) 打包 tar.gz / zip"
ARCHIVES=()
for target in "${TARGETS[@]}"; do
  goos="${target%/*}"
  goarch="${target#*/}"
  name="ysmcloset-$SAFE_VERSION-$goos-$goarch"
  if [ "$goos" = "windows" ]; then
    archive="$OUT_DIR/$name.zip"
    if [ -n "$ZIPTOOL" ]; then
      "$ZIPTOOL" -d "$STAGE/$name" -o "$archive" || fail "zip 打包失败：$name"
    else
      ( cd "$STAGE" && zip -qr "$archive" "$name" ) || fail "zip 打包失败：$name"
    fi
  else
    archive="$OUT_DIR/$name.tar.gz"
    tar -C "$STAGE" -czf "$archive" "$name" || fail "tar.gz 打包失败：$name"
  fi
  ARCHIVES+=("$archive")
  ok "$(basename "$archive")（$(stat -c %s "$archive") 字节）"
done

# ---- 6) 校验：回读归档 + 解包实跑 + 目标架构头 ---------------------------

step "6) 校验产物（归档条目 / ELF 与 PE 头 / 解包后实跑）"

elf_machine() { # elf_machine <file> → 十六进制 e_machine
  od -An -tx1 -j 18 -N 2 "$1" | tr -d ' \n'
}
pe_machine() { # pe_machine <file> → 十六进制 PE Machine
  local off
  off="$(od -An -tu4 -j 60 -N 4 "$1" | tr -d ' ')"
  od -An -tx1 -j $(( off + 4 )) -N 2 "$1" | tr -d ' \n'
}
assert_eq() { [ "$1" = "$2" ] || fail "$3（期望 $1，实际 $2）"; }

for target in "${TARGETS[@]}"; do
  goos="${target%/*}"
  goarch="${target#*/}"
  dir="$STAGE/ysmcloset-$SAFE_VERSION-$goos-$goarch"
  if [ "$goos" = "windows" ]; then
    assert_eq "4d5a" "$(od -An -tx1 -N 2 "$dir/bin/ysmcloset.exe" | tr -d ' \n')" "ysmcloset.exe 不是 PE（缺 MZ）"
    assert_eq "6486" "$(pe_machine "$dir/bin/ysmcloset.exe")" "ysmcloset.exe 的 Machine 不是 x86-64"
    assert_eq "6486" "$(pe_machine "$dir/bin/ysmcloset-worker.exe")" "ysmcloset-worker.exe 的 Machine 不是 x86-64"
    ok "windows/amd64：两个 PE32+ 都是 0x8664（x86-64）"
  elif [ "$goarch" = "amd64" ]; then
    assert_eq "3e00" "$(elf_machine "$dir/bin/ysmcloset")" "linux/amd64 的 e_machine 不是 0x3e"
    ok "linux/amd64：ELF e_machine=0x3e"
  else
    assert_eq "b700" "$(elf_machine "$dir/bin/ysmcloset")" "linux/arm64 的 e_machine 不是 0xb7（AArch64）"
    ok "linux/arm64：ELF e_machine=0xb7（AArch64）"
  fi
done

# 回读归档条目（证明压缩包可读、条目没丢）
if [ -n "$ZIPTOOL" ]; then
  "$ZIPTOOL" -l "$OUT_DIR/ysmcloset-$SAFE_VERSION-windows-amd64.zip" >"$WORK/zip-list.txt" \
    || fail "zip 回读失败"
  grep -q "bin/ysmcloset.exe" "$WORK/zip-list.txt" || fail "zip 里没有 bin/ysmcloset.exe"
  grep -q "bin/ysmcloset-worker.exe" "$WORK/zip-list.txt" || fail "zip 里没有 bin/ysmcloset-worker.exe"
  grep -q "web/index.html" "$WORK/zip-list.txt" || fail "zip 里没有 web/index.html"
  ok "zip 回读：$(tail -1 "$WORK/zip-list.txt")"
else
  ( cd "$OUT_DIR" && unzip -l "ysmcloset-$SAFE_VERSION-windows-amd64.zip" >/dev/null ) || fail "unzip -l 失败"
  ok "zip 回读通过（unzip -l）"
fi
tar -tzf "$OUT_DIR/ysmcloset-$SAFE_VERSION-linux-amd64.tar.gz" >"$WORK/tar-list.txt" || fail "tar 回读失败"
for want in "bin/ysmcloset" "bin/ysmcloset-worker" "web/index.html" "VERSION.txt"; do
  grep -q "/$want\$" "$WORK/tar-list.txt" || fail "tar 里没有 $want"
done
ok "tar.gz 回读：$(wc -l <"$WORK/tar-list.txt" | tr -d ' ') 个条目"

# 解包实跑（本机是 linux/amd64，只有这个目标可执行）
unpack="$WORK/unpack"
mkdir -p "$unpack"
tar -xzf "$OUT_DIR/ysmcloset-$SAFE_VERSION-linux-amd64.tar.gz" -C "$unpack" || fail "解包失败"
got_version="$("$unpack/ysmcloset-$SAFE_VERSION-linux-amd64/bin/ysmcloset" version)"
assert_eq "$VERSION" "$got_version" "解包后的 ysmcloset version 与发布版本号不符"
"$unpack/ysmcloset-$SAFE_VERSION-linux-amd64/bin/ysmcloset-worker" --help >/dev/null 2>&1 || true
ok "解包后实跑：bin/ysmcloset version → $got_version"

# ---- 7) 校验和与清单 ------------------------------------------------------

step "7) 生成 SHA256SUMS 与 VERSION.txt"
( cd "$OUT_DIR" && sha256sum $(for a in "${ARCHIVES[@]}"; do basename "$a"; done) >SHA256SUMS ) \
  || fail "生成 SHA256SUMS 失败"
cat >"$OUT_DIR/VERSION.txt" <<TXT
version:      $VERSION
commit:       $COMMIT
commit_date:  $COMMIT_DATE
build_time:   $BUILD_TIME
go:           $GO_VERSION
web_build:    $web_via
targets:      ${TARGETS[*]}
storage:      MariaDB 10.11+（schema 迁移 ${MIG_COUNT} 个，当前版本 ${MIG_VER}；SQLite 为可选备选后端）
verified:     linux/amd64（本机 x64 实测：构建、打包、解包后执行 ysmcloset version）
unverified:   windows/amd64（仅交叉编译，未在 Windows 11 x64 实机运行）
              linux/arm64（仅交叉编译，未在 arm64 机器运行）
backup:       ysmcloset backup --db-dsn "\$YSMCLOSET_DB_DSN" --out /backup/ysmcloset-\$(date +%F).sql
rollback:     没有 down 迁移；回滚 = ysmcloset restore（见 scripts/upgrade-rollback-drill.sh）
TXT
ok "SHA256SUMS：$(grep -c . "$OUT_DIR/SHA256SUMS") 条"

step "8) 完成"
printf "   产物目录：%s（其它版本的归档不会被删除；SHA256SUMS 只覆盖本次产物）\n" "$OUT_DIR"
( cd "$OUT_DIR" && ls -l && printf '\n' && cat SHA256SUMS && printf '\n' && sed -n '1,12p' VERSION.txt )
