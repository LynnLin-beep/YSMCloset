#!/usr/bin/env bash
# 安装并校验固定版本的 Go 工具链到 <repo>/.toolchain/go。
#
# 版本与摘要（M0 固定值，勿随意漂移；升级需在 docs/compat/toolchain.md 记录理由）：
#   go1.26.11 linux-amd64
#   sha256 9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec
#
# 说明：该摘要取自 mirrors.aliyun.com 的下载结果，首次落盘时记录（TOFU）。
# 在有网络的机器上应改用 https://go.dev/dl/?mode=json 公布的官方 sha256 交叉核对，
# 核对结果写入 docs/compat/toolchain.md。
set -euo pipefail

GO_VERSION="${GO_VERSION:-1.26.11}"
GO_SHA256="${GO_SHA256:-9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec}"
GO_OS="${GO_OS:-linux}"
GO_ARCH="${GO_ARCH:-amd64}"
MIRROR="${GOMIRROR:-https://mirrors.aliyun.com/golang}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST="$ROOT/.toolchain/go"

if [ -x "$DEST/bin/go" ] && "$DEST/bin/go" version 2>/dev/null | grep -q "go$GO_VERSION"; then
  echo "toolchain: go$GO_VERSION already installed at $DEST"
  exit 0
fi

TARBALL="go${GO_VERSION}.${GO_OS}-${GO_ARCH}.tar.gz"
DL="$ROOT/.toolchain/$TARBALL"
mkdir -p "$ROOT/.toolchain"

echo "toolchain: downloading $TARBALL from $MIRROR"
curl -fsSL -o "$DL" "$MIRROR/$TARBALL"

echo "toolchain: verifying sha256"
echo "$GO_SHA256  $DL" | sha256sum -c - || {
  echo "toolchain: checksum mismatch; refusing to install" >&2
  rm -f "$DL"
  exit 1
}

echo "toolchain: extracting to $DEST"
rm -rf "$DEST"
tar -C "$ROOT/.toolchain" -xzf "$DL"
rm -f "$DL"

"$DEST/bin/go" version
