#!/usr/bin/env bash
set -euo pipefail
umask 077

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DATA_DIR="${USAGEWIDGET_DATA_DIR:-$HOME/Library/Application Support/UsageWidget}"
PLIST="$HOME/Library/LaunchAgents/systems.edmundlim.usagewidget.server.plist"
CROSSUSAGE_SOURCE_URL="${CROSSUSAGE_URL:-}"

die() { printf 'usagewidget: %s\n' "$*" >&2; exit 1; }
command -v openssl >/dev/null 2>&1 || die "openssl is required"
tailscale="$(command -v tailscale 2>/dev/null || true)"
[[ -n $tailscale ]] || die "Tailscale must be installed and signed in on the target Mac"
dns="$($tailscale status --json | sed -n 's/.*"DNSName"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1 | sed 's/\.$//')"
[[ -n $dns ]] || die "could not determine the target Mac Tailscale name"
public_url="https://$dns/usagewidget"

mkdir -p "$DATA_DIR" "$HOME/Library/LaunchAgents"
DATA_DIR="$(cd "$DATA_DIR" && pwd)"
ENV_FILE="$DATA_DIR/server.env"
if [[ ! -f $ENV_FILE ]]; then
  crossusage=""
  for candidate in "$(command -v crossusage-cli 2>/dev/null || true)"; do
    if [[ -x $candidate ]]; then crossusage="$candidate"; break; fi
  done
  [[ -n $crossusage || -n $CROSSUSAGE_SOURCE_URL ]] || die "no working crossusage-cli found; install CrossUsage CLI or rerun with CROSSUSAGE_URL set to http://127.0.0.1:6736/v1/limits"
  token="$(openssl rand -hex 32)"
  {
    printf 'USAGEWIDGET_TOKEN=%q\n' "$token"
    printf 'USAGEWIDGET_PUBLIC_URL=%q\n' "$public_url"
    if [[ -n $crossusage && -z $CROSSUSAGE_SOURCE_URL ]]; then
      printf 'CROSSUSAGE_BIN=%q\n' "$crossusage"
      resources="$(cd "$(dirname "$crossusage")" && pwd)/resources"
      if [[ -d $resources/bundled_plugins ]]; then
        printf 'CROSSUSAGE_RESOURCES=%q\n' "$resources"
      fi
    else
      printf 'CROSSUSAGE_URL=%q\n' "$CROSSUSAGE_SOURCE_URL"
    fi
    printf 'DB_PATH=%q\n' "$DATA_DIR/usagewidget.db"
    printf 'LISTEN_ADDR=%q\n' '127.0.0.1:8377'
  } >"$ENV_FILE"
elif [[ -n $CROSSUSAGE_SOURCE_URL ]]; then
  tmp_env="$(mktemp "$DATA_DIR/server.env.XXXXXX")"
  grep -vE '^(CROSSUSAGE_BIN|CROSSUSAGE_URL|USAGEWIDGET_PUBLIC_URL)=' "$ENV_FILE" >"$tmp_env"
  printf 'CROSSUSAGE_URL=%q\nUSAGEWIDGET_PUBLIC_URL=%q\n' "$CROSSUSAGE_SOURCE_URL" "$public_url" >>"$tmp_env"
  mv -f "$tmp_env" "$ENV_FILE"
elif ! grep -q '^USAGEWIDGET_PUBLIC_URL=' "$ENV_FILE"; then
  printf 'USAGEWIDGET_PUBLIC_URL=%q\n' "$public_url" >>"$ENV_FILE"
fi

xml_escape() { printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }
plist_root="$(xml_escape "$ROOT")"
plist_data_dir="$(xml_escape "$DATA_DIR")"

cat >"$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>systems.edmundlim.usagewidget.server</string>
<key>ProgramArguments</key><array><string>/bin/bash</string><string>$plist_root/start-server.sh</string></array>
<key>EnvironmentVariables</key><dict><key>USAGEWIDGET_DATA_DIR</key><string>$plist_data_dir</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>$plist_data_dir/server.log</string>
<key>StandardErrorPath</key><string>$plist_data_dir/server-error.log</string>
</dict></plist>
EOF
launchctl bootout "gui/$(id -u)/systems.edmundlim.usagewidget.server" >/dev/null 2>&1 || true
launchctl bootstrap "gui/$(id -u)" "$PLIST"
launchctl kickstart -k "gui/$(id -u)/systems.edmundlim.usagewidget.server"
source "$ENV_FILE"
listen_addr="${LISTEN_ADDR:-127.0.0.1:8377}"
port="${listen_addr##*:}"
[[ $listen_addr == *:* && $port =~ ^[0-9]{1,5}$ ]] && (( 10#$port > 0 && 10#$port <= 65535 )) || die "invalid LISTEN_ADDR port"
host="${listen_addr%:*}"
case "$host" in ''|0.0.0.0) host=127.0.0.1 ;; '[::]') host='[::1]' ;; esac
local_url="http://${host}:$((10#$port))"
$tailscale serve --bg --https=443 --set-path=/usagewidget "$local_url" >/dev/null
for _ in {1..30}; do
  curl -fsS -H @- "$local_url/v1/health" <<<"Authorization: Bearer $USAGEWIDGET_TOKEN" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS -H @- "$local_url/v1/health" <<<"Authorization: Bearer $USAGEWIDGET_TOKEN" >/dev/null || die "installed server failed its health check"
printf 'UsageWidget is healthy at %s\n' "$public_url"
USAGEWIDGET_TOKEN="$USAGEWIDGET_TOKEN" exec "$ROOT/bin/usagewidget-qr" -url "$public_url"
