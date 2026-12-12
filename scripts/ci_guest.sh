#!/usr/bin/env bash
# Prepare one verified package and a separate Go test executable for a fresh guest.
set -euo pipefail
arch=$1 version=$2 commit=$3
case "$GOOS" in
  freebsd|linux) ;;
  *) echo "No guest for $GOOS/$arch" >&2; exit 1 ;;
esac
fixture=vm-fixture
archive="mobterm-cli_${version}_${GOOS}_${arch}.tar.gz"
mkdir "$fixture"
mkdir -p "$fixture"/{internal/cli,dist,tests}
cp install.sh "$fixture"
cp -R testdata "$fixture"
cp tests/{install_test,ci_guest}.py "$fixture/tests"
cp "dist/$archive" dist/checksums.txt "$fixture/dist"
sha256sum "dist/$archive" | cut -d' ' -f1 > "$fixture/archive.sha256"
printf '%s\n' "$GOOS" "$arch" "$version" "$commit" > "$fixture/target"
CGO_ENABLED=0 go test -trimpath -c -o "$fixture/internal/cli/cli.test" ./internal/cli
