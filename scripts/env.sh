#!/usr/bin/env bash
# YSMCloset 开发环境变量。用法：. scripts/env.sh
#
# 约束（见 docs/superpowers/specs/2026-11-18-ysmcloset-design.md）：
#   - 工具链固定版本，落在仓库内 .toolchain/（已 gitignore），不依赖系统安装。
#   - 不使用 $HOME：本机构建环境可能不可写；所有缓存都落在工作区内。
#   - 不使用 CGO/gcc：SQLite 走 modernc.org/sqlite（纯 Go）。

YSMCLOSET_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export YSMCLOSET_ROOT

# --- Go -------------------------------------------------------------------
export PATH="$YSMCLOSET_ROOT/.toolchain/go/bin:$PATH"
export GOPATH="$YSMCLOSET_ROOT/.toolchain/gopath"
export GOMODCACHE="$GOPATH/pkg/mod"
export GOCACHE="$GOPATH/cache/build"
export GOFLAGS="${GOFLAGS:--mod=mod}"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
export CGO_ENABLED=0

# 构建临时目录必须在可执行挂载点上；/tmp 在许多沙箱里是 noexec。
export YSMCLOSET_TMP="$YSMCLOSET_ROOT/.toolchain/tmp"
mkdir -p "$YSMCLOSET_TMP"
export TMPDIR="$YSMCLOSET_TMP"
export GOTMPDIR="$YSMCLOSET_TMP"

# --- Node / pnpm ----------------------------------------------------------
export PNPM_HOME="$YSMCLOSET_ROOT/.toolchain/pnpm-home"
export PNPM_STORE_DIR="$YSMCLOSET_ROOT/.toolchain/pnpm-store"
export npm_config_cache="$YSMCLOSET_ROOT/.toolchain/npm-cache"
mkdir -p "$PNPM_HOME" "$PNPM_STORE_DIR" "$npm_config_cache"
case ":$PATH:" in
  *":$PNPM_HOME:"*) ;;
  *) export PATH="$PNPM_HOME:$PATH" ;;
esac

# --- 本地运行时数据（不进 git）-------------------------------------------
export YSMCLOSET_DATA_DIR="${YSMCLOSET_DATA_DIR:-$YSMCLOSET_ROOT/.data}"
mkdir -p "$YSMCLOSET_DATA_DIR"
