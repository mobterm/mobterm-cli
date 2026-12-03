#!/usr/bin/env bash
# Runner labels are part of the coverage claim. Reject unexpected hosts.
set -eu
case "$1" in
  ubuntu-22.04|ubuntu-24.04) kernel=Linux; machine=x86_64; os=linux; arch=amd64 ;;
  ubuntu-22.04-arm|ubuntu-24.04-arm) kernel=Linux; machine=aarch64; os=linux; arch=arm64 ;;
  macos-15-intel|macos-26-intel) kernel=Darwin; machine=x86_64; os=darwin; arch=amd64 ;;
  macos-15|macos-26) kernel=Darwin; machine=arm64; os=darwin; arch=arm64 ;;
  *) echo "Unknown native runner: $1" >&2; exit 1 ;;
esac
uname -sm
test "$(uname -s)" = "$kernel"
test "$(uname -m)" = "$machine"
release=${1#*-}
release=${release%%-*}
if [[ "$os" == darwin ]]; then
  test "$(sysctl -in sysctl.proc_translated)" != 1
  test "$(sw_vers -productVersion | cut -d. -f1)" = "$release"
else
  . /etc/os-release
  test "$ID" = ubuntu
  test "$VERSION_ID" = "$release"
fi
if [[ "${2-}" == --go ]]; then
  go version
  test "$(go env GOHOSTOS)" = "$os"
  test "$(go env GOHOSTARCH)" = "$arch"
  test "$(go env GOOS)" = "$os"
  test "$(go env GOARCH)" = "$arch"
fi
