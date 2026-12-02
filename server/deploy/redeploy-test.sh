#!/usr/bin/env bash
# Exercise concurrent local builds with fake remote hosts; never deploy.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/redeploy.sh"
scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT
mkdir "$scratch/bin" "$scratch/builds" "$scratch/ready"
export PATH="$scratch/bin:$PATH" TMPDIR="$scratch/builds" READY="$scratch/ready"

cat > "$scratch/bin/ssh" <<'MOCK'
#!/usr/bin/env bash
set -eu
shift 2
case "$*" in
  host-*\ uname\ -m)
    case "$1" in
      host-amd64) echo x86_64 ;;
      host-arm64) echo aarch64 ;;
    esac ;;
  host-*\ getent\ passwd*) echo "/home/$1" ;;
esac
MOCK
cat > "$scratch/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -eu
[[ "$1" == build && "$2" == -o ]]
printf '%s %s\n' "$GOARCH" "$4" > "$3"
if [[ "$4" == ./cmd/usagewidget-collector ]]; then
  touch "$READY/$GOARCH"
fi
MOCK
cat > "$scratch/bin/scp" <<'MOCK'
#!/usr/bin/env bash
set -eu
shift 2
arch="${2%%:*}"
arch="${arch#host-}"
case "$2" in
  *:/tmp/usagewidgetd.new)
    # Neither run uploads until both have built both binaries.
    for ((i=0; i<200; i++)); do
      [[ -f "$READY/amd64" && -f "$READY/arm64" ]] && break
      sleep 0.05
    done
    [[ -f "$READY/amd64" && -f "$READY/arm64" ]]
    [[ "$(cat "$1")" == "$arch ./cmd/usagewidgetd" ]] ;;
  *:/tmp/usagewidget-collector.new)
    [[ "$(cat "$1")" == "$arch ./cmd/usagewidget-collector" ]] ;;
  *:/tmp/usagewidget-collector-user.conf.new)
    grep -qx "User=collector-$arch" "$1"
    grep -qF "/home/host-$arch/.linuxbrew/bin" "$1" ;;
esac
MOCK
chmod +x "$scratch/bin/"*

USAGEWIDGET_DEPLOY_HOST=host-amd64 USAGEWIDGET_COLLECTOR_USER=collector-amd64 bash "$script" > /dev/null &
amd=$!
USAGEWIDGET_DEPLOY_HOST=host-arm64 USAGEWIDGET_COLLECTOR_USER=collector-arm64 bash "$script" > /dev/null &
arm=$!
status=0
wait "$amd" || status=1
wait "$arm" || status=1
[[ "$status" == 0 ]]
[[ -z "$(ls -A "$TMPDIR")" ]]
echo "Concurrent redeploy artifacts are isolated and cleaned up."
