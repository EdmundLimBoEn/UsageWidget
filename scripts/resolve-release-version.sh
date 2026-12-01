#!/usr/bin/env bash
set -euo pipefail

case "$GITHUB_EVENT_NAME" in
  workflow_dispatch) value="${RELEASE_INPUT:-}" ;;
  push) value="${GITHUB_REF_NAME#v}" ;;
  *) exit 1 ;;
esac

if [[ ! "$value" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Release version must be MAJOR.MINOR.PATCH without a v prefix." >&2
  exit 1
fi

printf 'value=%s\n' "$value" >> "$GITHUB_OUTPUT"
