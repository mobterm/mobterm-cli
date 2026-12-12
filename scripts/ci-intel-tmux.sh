#!/usr/bin/env bash
# Use the macOS 15 x86_64 MacPorts binaries on both Intel runner images.
set -euo pipefail
cd "$1"

extract_macports_file() {
  local port=$1 sha=$2 member=$3
  local archive="$port.darwin_24.x86_64.tbz2"
  curl -fsSL --retry 2 --max-time 25 -o "$archive" "https://packages.macports.org/${port%%-*}/$archive"
  echo "$sha  $archive" | shasum -a 256 -c -
  tar -xOjf "$archive" "./opt/local/$member" > "${member##*/}"
}

extract_macports_file tmux-3.8_0+jemalloc+sixel a1942b7c94a8140d528ff45adaf6c9dce60391d502cfc1d07c714d491ce3b955 bin/tmux
extract_macports_file libevent-2.1.13_0 0a8f062f2724172268017adee89b374679192059e285a74dd91cace178fe21db lib/libevent_core-2.1.7.dylib
extract_macports_file ncurses-6.6_0 cdd5f6040625ae77d5795ef9f0bc053468214a8c5939d2dc2d25b1fc80996f31 lib/libncurses.6.dylib
extract_macports_file libutf8proc-2.12.0_0 0b413b1043fd223208e85930b6445f808dbd60068333a1d04ce435090019433c lib/libutf8proc.3.dylib
extract_macports_file jemalloc-5.4.0_0 e291d05d266a3b722a7c1fb94d485e85a7dcac7fe7e681527a2d3d1a62bfc44d lib/libjemalloc.2.dylib

# Keep the executable and its four libraries in the job's private directory.
for lib in *.dylib; do
  install_name_tool -change "/opt/local/lib/$lib" "@loader_path/$lib" tmux
done
chmod 755 tmux
