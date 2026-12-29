#!/usr/bin/env bash
# 由 scripts/install-chrome.sh 生成：把仓库内 Chrome 与其运行库放进当前 shell。
# 用法：. scripts/chrome-env.sh && chrome --version
YSMCLOSET_CHROME_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.toolchain/chrome"
export YSMCLOSET_CHROME_BIN="$YSMCLOSET_CHROME_ROOT/ext/chrome-headless-shell-linux64/chrome-headless-shell"
export LD_LIBRARY_PATH="$YSMCLOSET_CHROME_ROOT/root/usr/lib/x86_64-linux-gnu:$YSMCLOSET_CHROME_ROOT/root/lib/x86_64-linux-gnu:${LD_LIBRARY_PATH:-}"
chrome() { "$YSMCLOSET_CHROME_BIN" "$@"; }
