#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

output="$(mktemp)"
trap 'rm -f "$output"' EXIT

check() {
  local event="$1" input="$2" ref="$3" expected="$4"
  : > "$output"
  if GITHUB_EVENT_NAME="$event" RELEASE_INPUT="$input" GITHUB_REF_NAME="$ref" \
    GITHUB_OUTPUT="$output" bash scripts/resolve-release-version.sh 2>/dev/null; then
    [[ -n "$expected" && "$(cat "$output")" == "value=$expected" ]]
  else
    [[ -z "$expected" && ! -s "$output" ]]
  fi
}

check workflow_dispatch 0.1.2 master 0.1.2
check workflow_dispatch 12.34.567 master 12.34.567
check push '' v0.1.2 0.1.2
check workflow_dispatch '' master ''
check workflow_dispatch v0.1.2 master ''
check workflow_dispatch 1.2 master ''
check workflow_dispatch 1.2.3.4 master ''
check workflow_dispatch 1.2.3-beta master ''
check workflow_dispatch '1.2.3 ' master ''
check workflow_dispatch $'1.2.3\n' master ''
check workflow_dispatch '1.2.3/other' master ''
check push '' vlatest ''
check push '' vv1.2.3 ''

echo "Release version validation tests passed"
