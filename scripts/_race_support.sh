#!/usr/bin/env bash
# 检测本机能否运行 go test -race（需要 cgo + C 编译器）。
# 本沙箱：无 gcc 且 CGO_ENABLED=0，故 -race 不可用；CI 主机（ubuntu-latest）可用。
race_supported() {
  command -v gcc >/dev/null 2>&1 || command -v cc >/dev/null 2>&1 || return 1
  tmp="$(mktemp -d 2>/dev/null || echo "$TMPDIR/racecheck.$$")"
  mkdir -p "$tmp"
  cat >"$tmp/main.go" <<'GO'
package main
func main() {}
GO
  ( cd "$tmp" && cat >go.mod <<'GOM'
module racecheck
go 1.26.11
GOM
    CGO_ENABLED=1 GOFLAGS= go build -race -o /dev/null . >/dev/null 2>&1 )
  rc=$?
  rm -rf "$tmp"
  return $rc
}
