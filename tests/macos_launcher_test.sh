#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TEST_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TEST_DIR"' EXIT

mkdir -p "$TEST_DIR/path" "$TEST_DIR/custom collector/resources/bundled_plugins"
for tool in bash dirname mkdir openssl; do
  ln -s "$(command -v "$tool")" "$TEST_DIR/path/$tool"
done
collector="$TEST_DIR/custom collector/crossusage-cli"
printf '#!/bin/bash\nexit 0\n' >"$collector"
cat >"$TEST_DIR/daemon" <<'DAEMON'
#!/bin/bash
set -eu
[[ $CROSSUSAGE_BIN == "$EXPECTED_COLLECTOR" ]]
[[ $CROSSUSAGE_RESOURCES == "${EXPECTED_COLLECTOR%/*}/resources" ]]
DAEMON
chmod +x "$collector" "$TEST_DIR/daemon"

run_launcher() (
  unset CROSSUSAGE_URL USAGEWIDGET_CONFIG
  export PATH="$TEST_DIR/path"
  export CROSSUSAGE_BIN="$collector"
  export EXPECTED_COLLECTOR="$collector"
  export USAGEWIDGET_DAEMON="$TEST_DIR/daemon"
  export USAGEWIDGET_DATA_DIR="$1"
  bash "$ROOT/server/deploy/start-macos.sh"
)

run_launcher "$TEST_DIR/no-path-collector"

# An explicit executable must also take priority over a PATH installation.
ln -s "$collector" "$TEST_DIR/path/crossusage-cli"
run_launcher "$TEST_DIR/path-collector"

echo 'macOS launcher tests passed'
