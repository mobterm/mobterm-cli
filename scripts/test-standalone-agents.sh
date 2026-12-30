#!/usr/bin/env bash
# Official Linux x64 packages. Use a fresh home without the runner's other Agents.
set -euo pipefail
cli=$(realpath "${1:?expected mobterm-cli executable}")
check=$(realpath "$(dirname "$0")/test-standalone-agents.jq")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
mkdir -m 700 bin home

# Release build ID and SHA-512 come from the official updater’s manifests/linux_amd64.json.
curl --fail --silent --show-error --location --retry 3 \
  "https://storage.googleapis.com/antigravity-public/antigravity-cli/${ANTIGRAVITY_TEST_VERSION:?}-5246849309868032/linux-x64/cli_linux_x64.tar.gz" \
  -o agy.tar.gz
echo 'c094bc26f28e5fe1808ad9dc68362cb1e3d3baa02ddbc7431da85aee76a240887556cb34f412810cc953851b32e5cb9667013795d574b1bcfbb637c89f49c96a  agy.tar.gz' | sha512sum --check
tar -xOzf agy.tar.gz antigravity > bin/agy

curl --fail --silent --show-error --location --retry 3 \
  "https://github.com/can1357/oh-my-pi/releases/download/v${OMP_TEST_VERSION:?}/omp-linux-x64" \
  -o bin/omp
echo '567e8faef49761125e8ac6e0e6c02b299c2ca38d9d696f151d130da4d577d142  bin/omp' | sha256sum --check
chmod 700 bin/agy bin/omp

run_cli() {
  env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" MOBTERM_CONFIG_DIR="$work/store" \
    AGY_CLI_DISABLE_AUTO_UPDATE=true "$cli" "$@"
}

run_cli status --agents-json | jq -se -f "$check"
for agent in antigravity omp; do
  for operation in install uninstall; do
    run_cli hooks "$operation" --agent "$agent" --json | jq -e '.ok == true'
  done
done
