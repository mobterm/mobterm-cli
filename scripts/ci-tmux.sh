#!/bin/sh
# Build the upstream release in a job-private directory, including on guests.
set -eu
version=3.8b
digest=689bbbcd98b9c70fdca7b40227548ee4d55bf158899a29e9002bdbe011e10e88
if [ "$1" = --check ]; then
  [ "$(tmux -V)" = "tmux $version" ] || { echo "Expected tmux $version on PATH" >&2; exit 1; }
  exit 0
fi
scripts=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1"
bin=$(cd "$1" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
curl -fsSL --retry 3 --max-time 120 -o src.tar.gz \
  "https://github.com/tmux/tmux/releases/download/$version/tmux-$version.tar.gz"
python3 -c 'import hashlib, sys
if hashlib.sha256(open("src.tar.gz", "rb").read()).hexdigest() != sys.argv[1]:
    sys.exit("tmux checksum mismatch")' "$digest"
tar -xzf src.tar.gz
make=make
case "$(uname -sm)" in
  'Darwin x86_64')
    bash "$scripts/ci-intel-tmux.sh"
    export PKG_CONFIG=false CPPFLAGS="-I$work/opt/local/include" LDFLAGS="-L$work/static"
    ;;
  'Darwin arm64')
    export PKG_CONFIG_PATH="$(brew --prefix ncurses)/lib/pkgconfig:$(brew --prefix libevent)/lib/pkgconfig:$(brew --prefix utf8proc)/lib/pkgconfig"
    ;;
  FreeBSD*)
    make=gmake
    export CPPFLAGS=-I/usr/local/include LDFLAGS=-L/usr/local/lib
    ;;
esac
cd "tmux-$version"
set -- --enable-sixel --disable-jemalloc
if [ -n "${TMUX_ARMHF_ROOT:-}" ]; then
  root=$TMUX_ARMHF_ROOT
  arch=arm-linux-gnueabihf
  export CC="$arch-gcc --sysroot=$root -isystem $root/usr/include/$arch -isystem $root/usr/include"
  export LDFLAGS="-L$root/usr/lib/$arch -Wl,-rpath-link,$root/lib/$arch"
  export PKG_CONFIG_LIBDIR="$root/usr/lib/$arch/pkgconfig" PKG_CONFIG_SYSROOT_DIR="$root"
  set -- "$@" --build=x86_64-pc-linux-gnu --host="$arch"
fi
./configure "$@"
"$make" -s -j 4
if [ -n "${TMUX_ARMHF_ROOT:-}" ]; then
  actual=$(qemu-arm -L "$root" ./tmux -V)
else
  actual=$(./tmux -V)
fi
echo "$actual"
test "$actual" = "tmux $version"
install -m 755 tmux "$bin/tmux"
