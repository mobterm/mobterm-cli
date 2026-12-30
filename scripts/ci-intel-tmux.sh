#!/usr/bin/env bash
# Supply static libraries on the Intel images without relying on Homebrew.
# Invoked by ci-tmux.sh in its temporary build directory.
set -euo pipefail

extract_macports_port() {
  local port=$1 sha=$2
  local archive="$port.darwin_24.x86_64.tbz2"
  curl -fsSL --retry 2 --max-time 45 -o "$archive" "https://packages.macports.org/${port%%-*}/$archive"
  echo "$sha  $archive" | shasum -a 256 -c -
  tar -xjf "$archive" ./opt/local/include ./opt/local/lib
}

extract_macports_port libevent-2.1.13_0 0a8f062f2724172268017adee89b374679192059e285a74dd91cace178fe21db
extract_macports_port ncurses-6.6_0 cdd5f6040625ae77d5795ef9f0bc053468214a8c5939d2dc2d25b1fc80996f31
extract_macports_port libutf8proc-2.12.0_0 0b413b1043fd223208e85930b6445f808dbd60068333a1d04ce435090019433c
mkdir static
cp opt/local/lib/{libevent_core,libncurses,libutf8proc}.a static/
