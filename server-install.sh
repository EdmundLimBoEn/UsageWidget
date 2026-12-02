#!/usr/bin/env bash
# UsageWidget lifecycle installer for Ubuntu/Debian systemd hosts.
set -euo pipefail
umask 077

PREFIX=/opt/usagewidget
CONFIG_DIR=/etc/usagewidget
DATA_DIR=/var/lib/usagewidget
ENV_FILE="$CONFIG_DIR/env"
COLLECTOR_ENV="$CONFIG_DIR/collector.env"
BACKUP_DIR=/var/backups/usagewidget
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MANIFEST="$SCRIPT_DIR/release-manifest.json"
ACTION=install
REQUESTED_VERSION=""
PUBLIC_URL=""
COLLECTOR_USER=""
JSON=false
PURGE=false
YES=false
RESTORE_FILE=""
INCLUDE_APNS=false
PRESERVE_LOCAL_BUILD_FILE="$CONFIG_DIR/preserve-local-build"

say() { printf '%s\n' "$*"; }
warn() { printf 'usagewidget: warning: %s\n' "$*" >&2; }
die() { printf 'usagewidget: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "required tool not found: $1"; }
require_root() { [[ ${EUID:-$(id -u)} -eq 0 ]] || die "run this command as root (sudo server-install.sh ${ACTION})"; }

usage() {
  cat <<'EOF'
Usage: sudo ./server-install.sh [install] [--public-url URL] [--collector-user USER]
       sudo ./server-install.sh update [--version VERSION]
       sudo ./server-install.sh doctor [--json]
       sudo ./server-install.sh backup [--include-apns-key]
       sudo ./server-install.sh restore [--file ARCHIVE]
       sudo ./server-install.sh rotate-token
       sudo ./server-install.sh qr
       sudo ./server-install.sh uninstall [--purge --yes]
EOF
}

parse_args() {
  if [[ $# -gt 0 && $1 != --* ]]; then ACTION=$1; shift; fi
  case "$ACTION" in install|update|doctor|backup|restore|rotate-token|qr|uninstall) ;; *) usage; die "unknown action: $ACTION" ;; esac
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --version) [[ $# -ge 2 ]] || die "--version needs a value"; REQUESTED_VERSION=$2; shift 2 ;;
      --public-url) [[ $# -ge 2 ]] || die "--public-url needs a value"; PUBLIC_URL=${2%/}; shift 2 ;;
      --collector-user) [[ $# -ge 2 ]] || die "--collector-user needs a value"; COLLECTOR_USER=$2; shift 2 ;;
      --json) JSON=true; shift ;;
      --purge) PURGE=true; shift ;;
      --yes) YES=true; shift ;;
      --file) [[ $# -ge 2 ]] || die "--file needs a value"; RESTORE_FILE=$2; shift 2 ;;
      --include-apns-key) INCLUDE_APNS=true; shift ;;
      -h|--help) usage; exit 0 ;;
      *) die "unknown option: $1" ;;
    esac
  done
}

check_platform() {
  [[ -r /etc/os-release ]] || die "cannot identify operating system"
  # shellcheck disable=SC1091
  . /etc/os-release
  case "${ID:-}:${VERSION_ID:-}" in ubuntu:22.04|ubuntu:24.04|debian:12) ;; *) die "supported hosts are Ubuntu 22.04/24.04 and Debian 12 (found ${ID:-unknown} ${VERSION_ID:-unknown})" ;; esac
  map_arch "$(uname -m)"
  [[ -d /run/systemd/system ]] || die "systemd is required"
  for tool in curl jq sha256sum tar install openssl systemctl ss; do need "$tool"; done
  local port; port="$(listen_port)" || die "invalid LISTEN_ADDR port"
  if ! ss -ltn 2>/dev/null | awk '{print $4}' | grep -Eq "(^|:)$port$"; then :; elif ! systemctl is-active --quiet usagewidget 2>/dev/null; then die "loopback port $port is already in use"; fi
}

map_arch() {
  case "$1" in x86_64) HOST_ARCH=amd64 ;; aarch64|arm64) HOST_ARCH=arm64 ;; *) die "supported architectures are amd64 and arm64" ;; esac
}

read_env() { local key=$1; [[ -r $ENV_FILE ]] || return 1; sed -n "s/^${key}=//p" "$ENV_FILE" | tail -1; }
# Decode EnvironmentFile values without evaluating shell expansions or commands.
# Keep this separate from read_env, which returns raw values.
read_systemd_env() {
  local key=$1
  [[ -r $ENV_FILE ]] || return 1
  awk -v wanted="$key" '
    function finish() {
      if (name == wanted && state != "key" && state != "comment") result = value
      state = "key"; name = ""; value = ""; pending = ""
    }
    BEGIN { state = "key"; single = sprintf("%c", 39) }
    {
      line = $0 "\n"
      for (i = 1; i <= length(line); i++) {
        c = substr(line, i, 1)
        if (state == "comment") {
          if (c == "\n") finish()
        } else if (state == "key") {
          if (c == "\n") finish()
          else if (name == "" && c ~ /[ \t\r]/) continue
          else if (name == "" && (c == "#" || c == ";")) state = "comment"
          else if (c == "=") {
            sub(/[ \t\r]+$/, "", name); state = "before"
          } else name = name c
        } else if (state == "before") {
          if (c == "\n") finish()
          else if (c ~ /[ \t\r]/) continue
          else if (c == single) state = "single"
          else if (c == "\"") state = "double"
          else if (c == "\\") state = "escape"
          else { value = value c; state = "plain" }
        } else if (state == "plain") {
          if (c == "\n") finish()
          else if (c == "\\") { value = value pending; pending = ""; state = "escape" }
          else if (c ~ /[ \t\r]/) pending = pending c
          else { value = value pending c; pending = "" }
        } else if (state == "escape") {
          if (c != "\n") value = value c
          state = "plain"
        } else if (state == "single") {
          if (c == single) state = "before"
          else value = value c
        } else if (state == "double") {
          if (c == "\"") state = "before"
          else if (c == "\\") state = "double_escape"
          else value = value c
        } else if (state == "double_escape") {
          if (c != "\n") {
            if (c != "\"" && c != "\\" && c != "$" && c != "`") value = value "\\"
            value = value c
          }
          state = "double"
        }
      }
    }
    END {
      if (state != "key" && state != "comment") finish()
      printf "%s", result
    }
  ' "$ENV_FILE"
}

listen_port() {
  local addr port
  addr="${1-$(read_systemd_env LISTEN_ADDR || true)}"
  addr="${addr:-127.0.0.1:8377}"
  port="${addr##*:}"
  [[ $addr == *:* && $port =~ ^[0-9]{1,5}$ ]] && (( 10#$port > 0 && 10#$port <= 65535 )) || return 1
  printf '%d' "$((10#$port))"
}

local_url() {
  local addr host port
  addr="$(read_systemd_env LISTEN_ADDR || true)"
  addr="${addr:-127.0.0.1:8377}"
  port="$(listen_port "$addr")" || return 1
  host="${addr%:*}"
  case "$host" in ''|0.0.0.0) host=127.0.0.1 ;; '[::]') host='[::1]' ;; esac
  printf 'http://%s:%s' "$host" "$port"
}

health_ok() {
  local token code url expected_version="${1:-}"
  token="$(read_env USAGEWIDGET_TOKEN || true)"; [[ ${#token} -ge 32 ]] || return 1
  url="$(local_url)" || return 1
  code="$(curl -s --max-time 12 -o /tmp/usagewidget-health.$$ -w '%{http_code}' -H @- "$url/v1/health" <<<"Authorization: Bearer $token" || true)"
  [[ $code == 200 ]] && jq -e --arg version "$expected_version" '.service=="ok" and .database==true and ($version=="" or .version==$version)' /tmp/usagewidget-health.$$ >/dev/null 2>&1
  local result=$?; rm -f /tmp/usagewidget-health.$$; return "$result"
}

wait_for_health() {
  local attempts="${1:-30}" expected_version="${2:-}"
  for _ in $(seq 1 "$attempts"); do
    if health_ok "$expected_version"; then return 0; fi
    sleep 1
  done
  return 1
}

select_collector_user() {
  if [[ -z $COLLECTOR_USER && -n ${SUDO_USER:-} && ${SUDO_USER} != root ]]; then COLLECTOR_USER=$SUDO_USER; fi
  if [[ -z $COLLECTOR_USER ]]; then COLLECTOR_USER="$(getent passwd | awk -F: '$3>=1000 && $3<65534 && $7 !~ /(nologin|false)$/ {print $1; exit}')"; fi
  [[ -n $COLLECTOR_USER ]] || die "no unprivileged collector user found; pass --collector-user USER"
  local uid; uid="$(id -u "$COLLECTOR_USER" 2>/dev/null || true)"; [[ -n $uid && $uid -ne 0 ]] || die "collector user must be an existing unprivileged account"
}

detect_public_url() {
  if [[ -n $PUBLIC_URL ]]; then [[ $PUBLIC_URL == https://* ]] || die "--public-url must be HTTPS"; return; fi
  need tailscale
  local dns; dns="$(tailscale status --json 2>/dev/null | jq -r '.Self.DNSName // empty' | sed 's/\.$//')"
  [[ -n $dns ]] || die "Tailscale must already be logged in; run tailscale up first or pass --public-url"
  PUBLIC_URL="https://${dns}/usagewidget"
}

install_crossusage_if_needed() {
  local existing=""
  existing="$(command -v crossusage-cli 2>/dev/null || true)"
  if [[ -n $existing ]]; then
    CROSSUSAGE_BIN=$existing
    local dir; dir="$(cd "$(dirname "$existing")" && pwd)"
    if [[ -d $dir/resources/bundled_plugins ]]; then
      CROSSUSAGE_RESOURCES="$dir/resources"
    fi
    return
  fi
  [[ -r $MANIFEST ]] || die "release manifest is missing: $MANIFEST"
  if ! jq -e --arg a "$HOST_ARCH" '.crossusage.linux[$a].asset' "$MANIFEST" >/dev/null 2>&1; then
    die "no pinned CrossUsage CLI for ${HOST_ARCH}; install crossusage-cli on PATH, then rerun"
  fi
  local version asset digest url tmp dest
  version="$(jq -er '.crossusage.version' "$MANIFEST")"
  asset="$(jq -er --arg a "$HOST_ARCH" '.crossusage.linux[$a].asset' "$MANIFEST")"
  digest="$(jq -er --arg a "$HOST_ARCH" '.crossusage.linux[$a].sha256' "$MANIFEST")"
  url="https://github.com/barramee27/crossusage/releases/download/v${version}/${asset}"
  tmp="$(mktemp -d)"
  dest="$PREFIX/dependencies/crossusage-cli-$version-$HOST_ARCH"
  say "Downloading pinned CrossUsage CLI ${version} for ${HOST_ARCH}…"
  curl -fL --retry 3 -o "$tmp/$asset" "$url"
  printf '%s  %s\n' "$digest" "$tmp/$asset" | sha256sum -c - >/dev/null || die "CrossUsage checksum verification failed"
  rm -rf -- "$dest"
  install -d -m 0755 "$dest"
  tar -xzf "$tmp/$asset" -C "$dest"
  CROSSUSAGE_BIN="$dest/crossusage-cli"
  [[ -x $CROSSUSAGE_BIN ]] || die "CrossUsage archive did not contain crossusage-cli"
  if [[ -d $dest/resources/bundled_plugins ]]; then
    CROSSUSAGE_RESOURCES="$dest/resources"
  fi
  ln -sfn "$CROSSUSAGE_BIN" "$PREFIX/dependencies/crossusage-cli"
  rm -rf -- "$tmp"
}

configure_apns() {
  grep -q '^APNS_KEY_PATH=' "$ENV_FILE" && return 0
  [[ -t 0 ]] || return 0
  local answer key_path key_id team_id bundle_id environment
  read -r -p "Configure APNs push notifications now? [y/N] " answer
  [[ $answer == y || $answer == Y ]] || return 0
  read -r -p "Path to AuthKey_*.p8: " key_path
  read -r -p "APNs key ID: " key_id
  read -r -p "Apple developer team ID: " team_id
  read -r -p "App bundle ID: " bundle_id
  read -r -p "APNs environment [sandbox/production] (sandbox): " environment
  environment=${environment:-sandbox}
  [[ -r $key_path && -n $key_id && -n $team_id && -n $bundle_id ]] || die "APNs values are incomplete"
  [[ $environment == sandbox || $environment == production ]] || die "APNs environment must be sandbox or production"
  install -m 0640 -o root -g usagewidget "$key_path" "$CONFIG_DIR/AuthKey.p8"
  {
    printf 'APNS_KEY_PATH=%s/AuthKey.p8\n' "$CONFIG_DIR"
    printf 'APNS_KEY_ID=%s\n' "$key_id"
    printf 'APNS_TEAM_ID=%s\n' "$team_id"
    printf 'APNS_BUNDLE_ID=%s\n' "$bundle_id"
    printf 'APNS_ENV=%s\n' "$environment"
  } >>"$ENV_FILE"
}

validate_collector() {
  local home output
  local -a env_prefix
  home="$(getent passwd "$COLLECTOR_USER" | cut -d: -f6)"
  env_prefix=(env HOME="$home")
  if [[ -n ${CROSSUSAGE_RESOURCES:-} ]]; then
    env_prefix+=(CROSSUSAGE_RESOURCES="$CROSSUSAGE_RESOURCES")
  fi
  output="$(mktemp /tmp/usagewidget-crossusage-validation.XXXXXX)"
  if ! runuser -u "$COLLECTOR_USER" -- "${env_prefix[@]}" "$CROSSUSAGE_BIN" limits cursor >"$output" 2>/dev/null; then
    if jq -e '.schema == "crossusage.limits.v1"' "$output" >/dev/null 2>&1; then
      warn "CrossUsage returned limits JSON with provider errors; continuing so remaining catalog tools can still collect"
    else
      rm -f -- "$output"
      die "CrossUsage could not collect limits as '$COLLECTOR_USER'. Sign in to Cursor/Codex/Claude as that account, then rerun; credentials are never collected here"
    fi
  fi
  rm -f -- "$output"
}

write_collector_env() {
  {
    printf 'CROSSUSAGE_BIN=%s\n' "$CROSSUSAGE_BIN"
    if [[ -n ${CROSSUSAGE_RESOURCES:-} ]]; then
      printf 'CROSSUSAGE_RESOURCES=%s\n' "$CROSSUSAGE_RESOURCES"
    fi
    printf 'COLLECTOR_SOCKET=/run/usagewidget/collector.sock\n'
  } >"$COLLECTOR_ENV"
  chmod 0640 "$COLLECTOR_ENV"
  chown root:usagewidget "$COLLECTOR_ENV"
}

rewrite_legacy_collector_socket() {
  local file=$1 mode=$2
  [[ -f $file ]] || return 0
  grep -q '^COLLECTOR_SOCKET=/run/usagewidget/codexbar.sock$' "$file" || return 0
  local tmp
  tmp="$(mktemp "$file.XXXXXX")"
  awk '/^COLLECTOR_SOCKET=\/run\/usagewidget\/codexbar.sock$/{print "COLLECTOR_SOCKET=/run/usagewidget/collector.sock"; next} {print}' "$file" >"$tmp"
  chown root:usagewidget "$tmp"
  chmod "$mode" "$tmp"
  mv -f "$tmp" "$file"
}

strip_obsolete_env_keys() {
  [[ -f $ENV_FILE ]] || return 0
  local tmp
  tmp="$(mktemp "$CONFIG_DIR/env.XXXXXX")"
  grep -vE '^(USAGE_SOURCE|OPENUSAGE_|CODEXBAR_)' "$ENV_FILE" >"$tmp" || true
  chown root:usagewidget "$tmp"
  chmod 0600 "$tmp"
  mv -f "$tmp" "$ENV_FILE"
  rewrite_legacy_collector_socket "$ENV_FILE" 0600
  rewrite_legacy_collector_socket "$COLLECTOR_ENV" 0640
}

write_initial_env() {
  install -d -m 0750 -o root -g usagewidget "$CONFIG_DIR"
  install -d -m 0750 -o usagewidget -g usagewidget "$DATA_DIR"
  if [[ ! -e $ENV_FILE ]]; then
    local token; token="$(openssl rand -hex 32)"
    install -m 0600 -o root -g usagewidget /dev/null "$ENV_FILE"
    {
      printf 'USAGEWIDGET_TOKEN=%s\n' "$token"
      printf 'USAGEWIDGET_PUBLIC_URL=%s\n' "$PUBLIC_URL"
      printf 'DB_PATH=%s/usagewidget.db\n' "$DATA_DIR"
      printf 'LISTEN_ADDR=127.0.0.1:8377\n'
      printf 'COLLECTOR_SOCKET=/run/usagewidget/collector.sock\n'
    } >>"$ENV_FILE"
  elif ! grep -q '^USAGEWIDGET_PUBLIC_URL=' "$ENV_FILE"; then printf 'USAGEWIDGET_PUBLIC_URL=%s\n' "$PUBLIC_URL" >>"$ENV_FILE"; fi
  strip_obsolete_env_keys
  if [[ ! -e $COLLECTOR_ENV ]] || grep -qE '^(OPENUSAGE_|CODEXBAR_)' "$COLLECTOR_ENV"; then
    write_collector_env
  elif ! grep -q '^CROSSUSAGE_BIN=' "$COLLECTOR_ENV"; then
    write_collector_env
  fi
}

install_release() {
  [[ -r $MANIFEST ]] || die "release manifest missing"
  local version release_dir previous_target="" rollback_dir="" db_path suffix
  version="${REQUESTED_VERSION:-$(jq -r '.version' "$MANIFEST")}"; [[ $version != null && -n $version ]] || die "release version is missing"
  [[ -x $SCRIPT_DIR/bin/usagewidgetd && -x $SCRIPT_DIR/bin/usagewidget-collector ]] || die "run the installer from an extracted UsageWidget release bundle"
  if [[ -r $SCRIPT_DIR/CHECKSUMS.sha256 ]]; then (cd "$SCRIPT_DIR" && sha256sum -c CHECKSUMS.sha256 >/dev/null) || die "release bundle checksum verification failed"; fi
  [[ -L $PREFIX/current ]] && previous_target="$(readlink -f "$PREFIX/current")"
  release_dir="$PREFIX/releases/$version"
  # Never overwrite an existing release: it may still be a rollback target.
  if [[ -e $release_dir || -L $release_dir ]]; then
    release_dir="$(mktemp -d "$release_dir.XXXXXX")"
    chmod 0755 "$release_dir"
  fi
  install -d -m 0755 "$release_dir/bin" "$release_dir/deploy"
  install -m 0755 "$SCRIPT_DIR/bin/usagewidgetd" "$SCRIPT_DIR/bin/usagewidget-collector" "$release_dir/bin/"
  install -m 0755 "$SCRIPT_DIR/usagewidget" "$release_dir/bin/usagewidget"
  install -m 0644 "$SCRIPT_DIR/deploy/usagewidget.service" "$SCRIPT_DIR/deploy/usagewidget-collector.service" "$release_dir/deploy/"
  install -m 0755 "$SCRIPT_DIR/server-install.sh" "$release_dir/server-install.sh"
  install -m 0644 "$MANIFEST" "$release_dir/release-manifest.json"
  [[ -n $previous_target ]] && ln -sfn "$previous_target" "$PREFIX/previous"
  if [[ -n $previous_target ]]; then
    db_path="$(read_systemd_env DB_PATH)" || die "cannot read database path from $ENV_FILE"
    db_path="${db_path:-$DATA_DIR/usagewidget.db}"
    [[ $db_path == /* ]] || db_path="$DATA_DIR/$db_path"
    install -d -m 0700 "$BACKUP_DIR"
    rollback_dir="$(mktemp -d "$BACKUP_DIR/rollback.XXXXXX")"
    systemctl stop usagewidget || die "cannot stop daemon for database backup"
    # With the sole writer stopped, preserve the complete SQLite file set,
    # including any uncheckpointed WAL or hot journal left after a crash.
    for suffix in '' -wal -shm -journal; do
      if [[ -e $db_path$suffix ]]; then
        if ! cp -p -- "$db_path$suffix" "$rollback_dir/database$suffix"; then
          # No release switch or database mutation has happened yet.
          systemctl start usagewidget || die "cannot preserve rollback database; cannot restart existing daemon; partial backup retained at $rollback_dir"
          rm -rf -- "$rollback_dir"
          die "cannot preserve rollback database; existing daemon restarted"
        fi
      fi
    done
  fi
  ln -sfn "$release_dir" "$PREFIX/current.new"; mv -Tf "$PREFIX/current.new" "$PREFIX/current"
  ln -sfn "$PREFIX/current/bin/usagewidgetd" /usr/local/bin/usagewidgetd
  ln -sfn "$PREFIX/current/bin/usagewidget-collector" /usr/local/bin/usagewidget-collector
  ln -sfn "$PREFIX/current/bin/usagewidget" /usr/local/bin/usagewidget
  ln -sfn "$PREFIX/current/server-install.sh" /usr/local/bin/usagewidget-admin
  install -m 0644 "$release_dir/deploy/usagewidget.service" /etc/systemd/system/usagewidget.service
  install -m 0644 "$release_dir/deploy/usagewidget-collector.service" /etc/systemd/system/usagewidget-collector.service
  install -d -m 0755 /etc/systemd/system/usagewidget-collector.service.d
  printf '[Service]\nUser=%s\nGroup=usagewidget\n' "$COLLECTOR_USER" >/etc/systemd/system/usagewidget-collector.service.d/user.conf
  systemctl daemon-reload; systemctl enable usagewidget-collector usagewidget
  if ! systemctl restart usagewidget-collector usagewidget || ! wait_for_health 30 "$version"; then
    if [[ -n $previous_target ]]; then
      warn "restart or version health check failed; rolling back to $previous_target"
      systemctl stop usagewidget || die "cannot stop failed release; database backup retained at $rollback_dir"
      # Never let the old binary open the migrated database or its sidecars.
      for suffix in '' -wal -shm -journal; do
        rm -f -- "$db_path$suffix"
        if [[ -e $rollback_dir/database$suffix ]]; then
          cp -p -- "$rollback_dir/database$suffix" "$db_path$suffix" || die "cannot restore database; backup retained at $rollback_dir"
        fi
      done
      ln -sfn "$previous_target" "$PREFIX/current.new"; mv -Tf "$PREFIX/current.new" "$PREFIX/current"
      systemctl restart usagewidget-collector usagewidget
      wait_for_health 30 || die "rolled-back release failed health check; database backup retained at $rollback_dir"
      rm -rf -- "$rollback_dir"
    fi
    die "installed version failed to restart or pass its local version health check"
  fi
  if [[ -n $rollback_dir ]]; then rm -rf -- "$rollback_dir"; fi
}

configure_serve() {
  [[ $PUBLIC_URL == *".ts.net/usagewidget" ]] || return 0
  local url; url="$(local_url)" || die "invalid LISTEN_ADDR port"
  tailscale serve --bg --yes --https=443 --set-path=/usagewidget "$url" >/dev/null
}

print_qr() {
  need jq; need qrencode
  local url token encoded_url encoded_token payload
  url="$(read_env USAGEWIDGET_PUBLIC_URL || true)"; token="$(read_env USAGEWIDGET_TOKEN || true)"
  [[ $url == https://* && ${#token} -ge 32 ]] || die "server URL or bearer token is missing"
  encoded_url="$(printf '%s' "$url" | jq -sRr @uri)"
  encoded_token="$(printf '%s' "$token" | jq -sRr @uri)"
  payload="usagewidget://configure?v=1&server=${encoded_url}&token=${encoded_token}"
  warn "This QR grants full single-operator access to the server. Keep it private."
  printf '%s' "$payload" | qrencode -t ANSIUTF8
  unset payload token
}

do_install() {
  check_platform; select_collector_user; detect_public_url
  getent group usagewidget >/dev/null || groupadd --system usagewidget
  id usagewidget >/dev/null 2>&1 || useradd --system --gid usagewidget --home-dir "$DATA_DIR" --shell /usr/sbin/nologin usagewidget
  install -d -m 0755 "$PREFIX/releases" "$PREFIX/dependencies"
  install_crossusage_if_needed; validate_collector; write_initial_env; configure_apns
  if [[ -f $PRESERVE_LOCAL_BUILD_FILE && -x $PREFIX/current/bin/usagewidgetd ]]; then
    warn "preserving the server's marked local build"
    systemctl restart usagewidget-collector usagewidget
    wait_for_health 30 || die "preserved local build failed its health check"
  else
    install_release
  fi
  configure_serve
  say "UsageWidget is healthy at $PUBLIC_URL"
  if command -v qrencode >/dev/null; then print_qr; else warn "install qrencode, then run: sudo usagewidget-admin qr"; fi
  if ! grep -q '^APNS_KEY_PATH=' "$ENV_FILE"; then warn "APNs is not configured; installed in dashboard-only mode. Add APNS_KEY_PATH, APNS_KEY_ID, APNS_TEAM_ID, and APNS_BUNDLE_ID when ready."; fi
}

do_update() (
  check_platform
  local version url tmp arch_name asset
  if [[ -z $REQUESTED_VERSION ]]; then REQUESTED_VERSION="$(curl -fsSL https://api.github.com/repos/EdmundLimBoEn/UsageWidget/releases/latest | jq -er '.tag_name' | sed 's/^v//')"; fi
  version=$REQUESTED_VERSION; arch_name=$HOST_ARCH
  asset="usagewidget-${version}-linux-${arch_name}.tar.gz"
  url="${USAGEWIDGET_RELEASE_BASE_URL:-https://github.com/EdmundLimBoEn/UsageWidget/releases/download/v${version}}/${asset}"
  tmp="$(mktemp -d)"; trap 'rm -rf -- "$tmp"' EXIT
  curl -fL --retry 3 -o "$tmp/$asset" "$url"
  curl -fL --retry 3 -o "$tmp/$asset.sha256" "$url.sha256"
  (cd "$tmp" && sha256sum -c "$asset.sha256" >/dev/null) || die "release archive checksum verification failed"
  tar -xzf "$tmp/$asset" -C "$tmp"
  "$tmp/usagewidget-$version-linux-$arch_name/server-install.sh" install --version "$version" --collector-user "$(systemctl show usagewidget-collector -p User --value)" --public-url "$(read_env USAGEWIDGET_PUBLIC_URL)"
)

do_doctor() {
  local service=false database=false schema=0 version=unknown collector=unknown apns=false
  systemctl is-active --quiet usagewidget 2>/dev/null && service=true
  if health_ok; then local token; token="$(read_env USAGEWIDGET_TOKEN)"; local health url; url="$(local_url)" || return 1; health="$(curl -fsS -H @- "$url/v1/health" <<<"Authorization: Bearer $token")"; schema="$(jq -r '.schemaVersion // 0' <<<"$health")"; version="$(jq -r '.version // "unknown"' <<<"$health")"; collector="$(jq -r '.collector.status // "unknown"' <<<"$health")"; apns="$(jq -r '.apns' <<<"$health")"; database=true; fi
  if $JSON; then jq -n --argjson service "$service" --argjson database "$database" --argjson schema "$schema" --arg version "$version" --arg collector "$collector" --argjson apns "$apns" '{service:$service,database:$database,schemaVersion:$schema,version:$version,collector:$collector,apns:$apns,credentials:"redacted"}'
  else say "service: $service"; say "database: $database (schema $schema)"; say "version: $version"; say "collector: $collector"; say "apns: $apns"; say "credentials: redacted"; fi
  $service && $database
}

do_backup() {
  need sqlite3; install -d -m 0700 -o root -g root "$BACKUP_DIR"; local stamp work archive db_path pending sequence=0; stamp="$(date -u +%Y%m%dT%H%M%SZ)"; work="$(mktemp -d)"; archive="$BACKUP_DIR/usagewidget-$stamp.tar.gz"
  db_path="$(read_systemd_env DB_PATH)"
  db_path="${db_path:-$DATA_DIR/usagewidget.db}"
  [[ $db_path == /* ]] || db_path="$DATA_DIR/$db_path"
  if ! sqlite3 -readonly "$db_path" ".backup '$work/usagewidget.db'"; then
    rm -rf -- "$work"
    die "database backup failed"
  fi
  install -m 0600 "$ENV_FILE" "$work/env"
  if $INCLUDE_APNS; then local key; key="$(read_env APNS_KEY_PATH || true)"; [[ -n $key && -r $key ]] && install -m 0600 "$key" "$work/apns-key.p8"; fi
  pending="$(mktemp "$BACKUP_DIR/.usagewidget-$stamp.XXXXXX")"
  if ! tar -czf "$pending" -C "$work" .; then
    rm -rf -- "$work" "$pending"
    die "archive creation failed"
  fi
  rm -rf -- "$work"
  # Publish without replacing an existing recovery point, even during concurrent backups.
  while ! ln -T -- "$pending" "$archive" 2>/dev/null; do
    if [[ ! -e $archive && ! -L $archive ]]; then
      rm -f -- "$pending"
      die "archive publication failed"
    fi
    sequence=$((sequence + 1))
    printf -v archive '%s/usagewidget-%s_%06d.tar.gz' "$BACKUP_DIR" "$stamp" "$sequence"
  done
  rm -f -- "$pending"
  say "$archive"
}

validate_restore_database() {
  local db=$1 version
  [[ $(sqlite3 -batch -bail -readonly "$db" 'PRAGMA integrity_check;') == ok ]] || return 1
  local migration_table
  migration_table="$(sqlite3 -batch -bail -readonly "$db" "SELECT count(*) FROM sqlite_master WHERE name='schema_migrations';")" || return 1
  if [[ $migration_table == 0 ]]; then
    version=0
  else
    version="$(sqlite3 -batch -bail -readonly "$db" 'SELECT MAX(version) FROM schema_migrations;')" || return 1
    # Keep the supported migration range in sync with server/store.go.
    case "$version" in 1|2|3) ;; *) return 1 ;; esac
  fi
  sqlite3 -batch -bail -readonly "$db" '
    SELECT id, fetched_at, payload FROM snapshots LIMIT 0;
    SELECT key, value FROM settings LIMIT 0;
    SELECT device_id, apns_token, widget_token, updated_at FROM devices LIMIT 0;
    SELECT event_key, created_at FROM events LIMIT 0;
    SELECT window_id, used_percent, resets_at, credits_available, updated_at FROM window_state LIMIT 0;
    SELECT id, polled_at, success, snapshot_changed, duration_ms, error FROM poll_runs LIMIT 0;
  ' || return 1
  # Only the recognized legacy base schema may enter the daemon's migration path.
  if (( version == 0 )); then
    "$PREFIX/current/bin/usagewidgetd" --migrate-db "$db" || return 1
    version="$(sqlite3 -batch -bail -readonly "$db" 'SELECT MAX(version) FROM schema_migrations;')" || return 1
    [[ $version == 3 ]] || return 1
  fi
  if (( version >= 2 )); then
    sqlite3 -batch -bail -readonly "$db" '
      SELECT event_key, device_id, payload, created_at FROM pending_alerts LIMIT 0;
      SELECT device_id, window_id, reset_epoch, policy_fingerprint, last_delivered_at FROM alert_delivery_state LIMIT 0;
    ' || return 1
  fi
  if (( version >= 3 )); then
    sqlite3 -batch -bail -readonly "$db" 'SELECT registration_generation FROM devices LIMIT 0;' || return 1
  fi
}

do_restore() (
  [[ -n $RESTORE_FILE ]] || RESTORE_FILE="$(find "$BACKUP_DIR" -maxdepth 1 -type f -name 'usagewidget-*.tar.gz' -print | sort | tail -1)"
  [[ -f $RESTORE_FILE ]] || die "backup archive not found"
  if tar -tzf "$RESTORE_FILE" | grep -Eq '(^/|(^|/)\.\.(/|$))'; then die "backup contains unsafe paths"; fi
  need sqlite3
  local listing db_path archived_db_path restore_env="$ENV_FILE" suffix path i
  local -a destinations sources modes owners
  listing="$(tar -tvf "$RESTORE_FILE")" || die "cannot list backup archive"
  if grep -qvE '^[-d]' <<<"$listing"; then die "backup contains unsupported entry types"; fi
  # main requires root; keep the fresh staging directory root-owned during extraction.
  work="$(mktemp -d)"
  trap 'rm -rf -- "$work"' EXIT
  tar -xzf "$RESTORE_FILE" --no-same-owner -C "$work"
  [[ -f $work/usagewidget.db && ! -L $work/usagewidget.db ]] || die "backup has no database"
  # Validate the standalone backup, never an archive-supplied SQLite sidecar.
  staged="$(mktemp -d "$work/staged.XXXXXX")"
  mv -- "$work/usagewidget.db" "$staged/database"
  validate_restore_database "$staged/database" || die "backup database is invalid or has an unsupported schema"
  [[ -f $work/env && ! -L $work/env ]] && restore_env="$work/env"
  db_path="$(read_systemd_env DB_PATH)" || die "cannot read database path from $ENV_FILE"
  db_path="${db_path:-$DATA_DIR/usagewidget.db}"
  [[ $db_path == /* ]] || db_path="$DATA_DIR/$db_path"
  if [[ $restore_env == "$work/env" ]]; then
    archived_db_path="$(ENV_FILE="$restore_env" read_systemd_env DB_PATH)" || die "cannot read database path from backup environment"
    archived_db_path="${archived_db_path:-$DATA_DIR/usagewidget.db}"
    [[ $archived_db_path == /* ]] || archived_db_path="$DATA_DIR/$archived_db_path"
    [[ $archived_db_path == "$db_path" ]] || die "backup database path does not match receiving installation"
  fi
  destinations=("$db_path")
  sources=("$staged/database")
  modes=(0600)
  owners=(usagewidget)
  for suffix in -wal -shm -journal; do
    destinations+=("$db_path$suffix")
    sources+=("")
    modes+=("")
    owners+=("")
  done
  if [[ $restore_env == "$work/env" ]]; then
    destinations+=("$ENV_FILE"); sources+=("$restore_env"); modes+=(0600); owners+=(root)
  fi
  if [[ -f $work/apns-key.p8 && ! -L $work/apns-key.p8 ]]; then
    destinations+=("$CONFIG_DIR/AuthKey.p8"); sources+=("$work/apns-key.p8"); modes+=(0640); owners+=(root)
  fi

  rollback="$(mktemp -d)"
  retain_rollback=false
  trap 'rm -rf -- "$work"; if ! $retain_rollback; then rm -rf -- "$rollback"; fi' EXIT
  systemctl stop usagewidget || die "cannot stop daemon for restore"
  for i in "${!destinations[@]}"; do
    path=${destinations[i]}
    if [[ -e $path || -L $path ]]; then
      if ! cp -p -- "$path" "$rollback/$i"; then
        systemctl start usagewidget || die "cannot restart existing daemon"
        die "cannot preserve restore destination; existing daemon restarted"
      fi
    fi
  done

  retain_rollback=true
  restore_failed=false
  for i in "${!destinations[@]}"; do
    path=${destinations[i]}
    if [[ -z ${sources[i]} ]]; then
      rm -f -- "$path" || { restore_failed=true; break; }
    else
      install -m "${modes[i]}" -o "${owners[i]}" -g usagewidget "${sources[i]}" "$path" || { restore_failed=true; break; }
    fi
  done
  local serve_failed=false
  if $restore_failed || ! systemctl start usagewidget || ! wait_for_health 30; then
    restore_failed=true
  elif ! (PUBLIC_URL="$(read_systemd_env USAGEWIDGET_PUBLIC_URL)" && configure_serve); then
    restore_failed=true
    serve_failed=true
  fi
  if $restore_failed; then
    systemctl stop usagewidget || die "cannot stop failed restore; backup retained at $rollback"
    for i in "${!destinations[@]}"; do
      path=${destinations[i]}
      rm -f -- "$path" || die "cannot roll back restore; backup retained at $rollback"
      if [[ -e $rollback/$i ]]; then
        cp -p -- "$rollback/$i" "$path" || die "cannot roll back restore; backup retained at $rollback"
      fi
    done
    systemctl start usagewidget || die "cannot restart original daemon; backup retained at $rollback"
    wait_for_health 30 || die "original daemon failed health check; backup retained at $rollback"
    if $serve_failed; then
      (PUBLIC_URL="$(read_systemd_env USAGEWIDGET_PUBLIC_URL)" && configure_serve) || die "cannot restore original Serve route; backup retained at $rollback"
      retain_rollback=false
      die "restored server failed to configure Serve route"
    fi
    retain_rollback=false
    die "restored server failed health check"
  fi
  retain_rollback=false
  say "Restore complete"
)

do_rotate_token() {
  local old new tmp; old="$(read_env USAGEWIDGET_TOKEN)"; new="$(openssl rand -hex 32)"; tmp="$(mktemp "$CONFIG_DIR/env.XXXXXX")"
  USAGEWIDGET_ROTATION_TOKEN="$new" awk 'BEGIN{token=ENVIRON["USAGEWIDGET_ROTATION_TOKEN"]; done=0} /^USAGEWIDGET_TOKEN=/{print "USAGEWIDGET_TOKEN=" token; done=1; next} {print} END{if(!done) print "USAGEWIDGET_TOKEN=" token}' "$ENV_FILE" >"$tmp"; chown root:usagewidget "$tmp"; chmod 0600 "$tmp"; mv -f "$tmp" "$ENV_FILE"; systemctl restart usagewidget
  if ! wait_for_health 30; then USAGEWIDGET_ROTATION_TOKEN="$old" awk 'BEGIN{token=ENVIRON["USAGEWIDGET_ROTATION_TOKEN"]} /^USAGEWIDGET_TOKEN=/{print "USAGEWIDGET_TOKEN=" token; next} {print}' "$ENV_FILE" >"$tmp"; mv -f "$tmp" "$ENV_FILE"; systemctl restart usagewidget; die "token rotation failed and was rolled back"; fi
  say "Token rotated. Every existing phone is now invalidated; scan the replacement QR."
  print_qr
}

do_uninstall() {
  systemctl disable --now usagewidget usagewidget-collector 2>/dev/null || true
  rm -f /etc/systemd/system/usagewidget.service /etc/systemd/system/usagewidget-collector.service /etc/systemd/system/usagewidget-collector.service.d/user.conf
  rmdir /etc/systemd/system/usagewidget-collector.service.d 2>/dev/null || true
  rm -f /usr/local/bin/usagewidgetd /usr/local/bin/usagewidget-collector /usr/local/bin/usagewidget /usr/local/bin/usagewidget-admin
  systemctl daemon-reload
  if $PURGE; then
    if ! $YES; then read -r -p "Permanently delete /opt/usagewidget, /etc/usagewidget, and /var/lib/usagewidget? [y/N] " answer; [[ $answer == y || $answer == Y ]] || die "purge cancelled"; fi
    rm -rf -- /opt/usagewidget /etc/usagewidget /var/lib/usagewidget
    say "Purged exact UsageWidget configuration, releases, and data paths; this is not recoverable unless backed up."
  else rm -rf -- /opt/usagewidget; say "Uninstalled binaries. Configuration and data were preserved in /etc/usagewidget and /var/lib/usagewidget."; fi
}

main() {
  parse_args "$@"; require_root
  case "$ACTION" in install) do_install ;; update) do_update ;; doctor) do_doctor ;; backup) do_backup ;; restore) do_restore ;; rotate-token) do_rotate_token ;; qr) print_qr ;; uninstall) do_uninstall ;; esac
}
if [[ ${BASH_SOURCE[0]} == "$0" ]]; then main "$@"; fi
