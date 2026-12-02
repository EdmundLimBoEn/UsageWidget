#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=../server-install.sh
source "$ROOT/server-install.sh"
DEFAULT_BACKUP_DIR=$BACKUP_DIR

TEST_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TEST_DIR"' EXIT
export TMPDIR="$TEST_DIR/tmp"
CONFIG_DIR="$TEST_DIR/config"
DATA_DIR="$TEST_DIR/data"
ENV_FILE="$CONFIG_DIR/env"
mkdir -p "$TMPDIR" "$CONFIG_DIR" "$DATA_DIR" "$TEST_DIR/archive/nested"
database() {
  local path=$1 row=$2 version=${3:-3}
  rm -f -- "$path" "$path-wal" "$path-shm" "$path-journal"
  python3 - "$ROOT" "$path" "$row" "$version" <<'PYDB'
import pathlib, re, sqlite3, sys
root, path, row, version = sys.argv[1:]
version = int(version)
source = (pathlib.Path(root) / "server/store.go").read_text()
with sqlite3.connect(path) as db:
    db.executescript(re.search(r'const schema = `(.*?)`', source, re.S)[1])
    for target in range(2, version + 1):
        migration = re.search(r'if version < ' + str(target) + r' \{.*?tx.Exec\(`(.*?)`\)', source, re.S)[1]
        db.executescript(migration)
    db.execute("INSERT INTO schema_migrations VALUES(?, 'fixture')", (version,))
    db.execute("INSERT INTO settings VALUES('sentinel', ?)", (row,))
PYDB
}
rows() { sqlite3 -readonly "$1" "SELECT value FROM settings WHERE key='sentinel'"; }
database "$TEST_DIR/archive/usagewidget.db" backup
printf 'environment fixture\n' >"$TEST_DIR/archive/env"
printf 'key fixture\n' >"$TEST_DIR/archive/apns-key.p8"
printf 'private fixture\n' >"$TEST_DIR/private"
chmod 0600 "$TEST_DIR/private"

# Run real tar/install operations in temporary directories without root or services.
OPERATIONS="$TEST_DIR/operations"
install() {
  printf 'install %s\n' "$*" >>"$OPERATIONS"
  local -a args=()
  while [[ $# -gt 0 ]]; do
    case "$1" in
      -o|-g) shift 2 ;;
      *) args+=("$1"); shift ;;
    esac
  done
  if [[ ${MODE:-} == install-failure && ${args[-1]} == "$CONFIG_DIR/AuthKey.p8" ]]; then return 1; fi
  command install "${args[@]}"
}
RUNNING="$TEST_DIR/running"
MODE=success
systemctl() {
  printf 'systemctl %s\n' "$*" >>"$OPERATIONS"
  case "$1" in
    stop) printf stopped >"$RUNNING" ;;
    start)
      if [[ $MODE == start-failure && $(rows "$(destination)") == backup ]]; then return 1; fi
      printf running >"$RUNNING"
      ;;
  esac
}
destination() {
  local path
  path="$(read_systemd_env DB_PATH)"
  path="${path:-$DATA_DIR/usagewidget.db}"
  [[ $path == /* ]] || path="$DATA_DIR/$path"
  printf '%s' "$path"
}
wait_for_health() {
  [[ $(cat "$RUNNING") == running ]] || return 1
  local path
  path="$(destination)"
  [[ $(sqlite3 -readonly "$path" 'PRAGMA integrity_check') == ok ]] || return 1
  if [[ $MODE == legacy ]]; then
    [[ $(sqlite3 -readonly "$path" "SELECT value FROM settings WHERE key='poll_interval_minutes'") == 15 ]] || return 1
  else
    [[ -n $(rows "$path") ]] || return 1
  fi
  [[ $MODE != health-failure || $(rows "$path") != backup ]]
}
tar() {
  case "$1" in -x*) printf 'extract\n' >>"$OPERATIONS" ;; esac
  command tar "$@"
}

RESTORE_FILE="$TEST_DIR/normal.tar.gz"
tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" .
database "$DATA_DIR/usagewidget.db" original
printf 'original environment\n' >"$ENV_FILE"
printf 'original key\n' >"$CONFIG_DIR/AuthKey.p8"
printf running >"$RUNNING"
: >"$OPERATIONS"
(do_restore) >"$TEST_DIR/output" 2>&1
[[ $(rows "$DATA_DIR/usagewidget.db") == backup ]]
cmp "$TEST_DIR/archive/env" "$ENV_FILE"
cmp "$TEST_DIR/archive/apns-key.p8" "$CONFIG_DIR/AuthKey.p8"
grep -Fxq 'systemctl stop usagewidget' "$OPERATIONS"
grep -Fxq 'systemctl start usagewidget' "$OPERATIONS"

# An unclean shutdown leaves the original sentinel in the WAL, not the main file.
live_database() {
  database "$DATA_DIR/usagewidget.db" checkpointed
  python3 - "$DATA_DIR/usagewidget.db" <<'PYDB'
import os, sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.execute("PRAGMA journal_mode=WAL")
db.execute("UPDATE settings SET value='original' WHERE key='sentinel'")
db.commit()
os._exit(0)
PYDB
  [[ -s $DATA_DIR/usagewidget.db-wal && -s $DATA_DIR/usagewidget.db-shm ]]
  printf 'original environment\n' >"$ENV_FILE"
  printf 'original key\n' >"$CONFIG_DIR/AuthKey.p8"
  printf running >"$RUNNING"
}
restore_result() {
  set +e
  (set -e; do_restore) >"$TEST_DIR/output" 2>&1
  result=$?
  set -e
}
PREFIX="$TEST_DIR/prefix"
mkdir -p "$PREFIX/current/bin"
(cd "$ROOT/server" && go build -o "$PREFIX/current/bin/usagewidgetd" ./cmd/usagewidgetd)
for invalid in text unrelated incomplete future; do
  live_database
  mkdir -p "$TEST_DIR/invalid"
  case "$invalid" in
    text) printf 'not SQLite\n' >"$TEST_DIR/invalid/usagewidget.db" ;;
    unrelated) rm -f "$TEST_DIR/invalid/usagewidget.db"; sqlite3 "$TEST_DIR/invalid/usagewidget.db" 'CREATE TABLE unrelated(id)' ;;
    incomplete) rm -f "$TEST_DIR/invalid/usagewidget.db"; sqlite3 "$TEST_DIR/invalid/usagewidget.db" 'CREATE TABLE schema_migrations(version INTEGER); INSERT INTO schema_migrations VALUES(3)' ;;
    future) database "$TEST_DIR/invalid/usagewidget.db" future; sqlite3 "$TEST_DIR/invalid/usagewidget.db" 'INSERT INTO schema_migrations VALUES(999, 999)' ;;
  esac
  RESTORE_FILE="$TEST_DIR/invalid.tar.gz"
  tar -czf "$RESTORE_FILE" -C "$TEST_DIR/invalid" .
  : >"$OPERATIONS"
  restore_result
  [[ $result != 0 ]]
  [[ $(grep -c '^systemctl ' "$OPERATIONS" || true) == 0 ]]
  [[ $(cat "$RUNNING") == running && $(rows "$DATA_DIR/usagewidget.db") == original ]]
done

RESTORE_FILE="$TEST_DIR/normal.tar.gz"
for MODE in install-failure start-failure health-failure success; do
  live_database
  : >"$OPERATIONS"
  restore_result
  [[ $(cat "$RUNNING") == running ]]
  if [[ $MODE == success ]]; then
    [[ $result == 0 && $(rows "$DATA_DIR/usagewidget.db") == backup ]]
    [[ ! -e $DATA_DIR/usagewidget.db-wal && ! -e $DATA_DIR/usagewidget.db-shm && ! -e $DATA_DIR/usagewidget.db-journal ]]
    cmp "$TEST_DIR/archive/env" "$ENV_FILE"
    cmp "$TEST_DIR/archive/apns-key.p8" "$CONFIG_DIR/AuthKey.p8"
  else
    [[ $result != 0 && $(rows "$DATA_DIR/usagewidget.db") == original ]]
    [[ $(cat "$ENV_FILE") == 'original environment' ]]
    [[ $(cat "$CONFIG_DIR/AuthKey.p8") == 'original key' ]]
  fi
done
MODE=success

# Restoring a different listener must reconcile the managed Serve route.
(
  printf 'LISTEN_ADDR=127.0.0.1:19001\nUSAGEWIDGET_PUBLIC_URL=https://example.ts.net/usagewidget\n' >"$TEST_DIR/archive/env"
  RESTORE_FILE="$TEST_DIR/serve.tar.gz"
  tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" usagewidget.db env
  tailscale() {
    [[ $* == 'serve --bg --yes --https=443 --set-path=/usagewidget '* ]] || return 1
    printf '%s' "${*: -1}" >"$TEST_DIR/serve-target"
    [[ $MODE != serve-failure || ${*: -1} != http://127.0.0.1:19001 ]]
  }
  for MODE in success serve-failure; do
    live_database
    printf 'LISTEN_ADDR=127.0.0.1:19002\nUSAGEWIDGET_PUBLIC_URL=https://example.ts.net/usagewidget\n' >"$ENV_FILE"
    printf 'http://127.0.0.1:19002' >"$TEST_DIR/serve-target"
    restore_result
    if [[ $MODE == success ]]; then
      [[ $result == 0 && $(cat "$TEST_DIR/serve-target") == http://127.0.0.1:19001 ]]
    else
      [[ $result != 0 && $(cat "$TEST_DIR/serve-target") == http://127.0.0.1:19002 ]]
      [[ $(rows "$DATA_DIR/usagewidget.db") == original ]]
      ! grep -Fq 'Restore complete' "$TEST_DIR/output"
    fi
  done
)
printf 'environment fixture\n' >"$TEST_DIR/archive/env"

assert_rejected() {
  : >"$OPERATIONS"
  if (do_restore) >"$TEST_DIR/output" 2>&1; then
    echo "restore accepted unsafe archive: $1" >&2
    exit 1
  fi
  grep -Fq 'backup contains unsupported entry types' "$TEST_DIR/output"
  # Rejection must happen before extraction, service changes, or installation.
  [[ ! -s $OPERATIONS ]]
}

for member in usagewidget.db env apns-key.p8; do
  mv "$TEST_DIR/archive/$member" "$TEST_DIR/saved"
  ln -s "$TEST_DIR/private" "$TEST_DIR/archive/$member"
  RESTORE_FILE="$TEST_DIR/symlink.tar.gz"
  tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" .
  assert_rejected "symlink $member"
  rm "$TEST_DIR/archive/$member"
  mv "$TEST_DIR/saved" "$TEST_DIR/archive/$member"
done

ln "$TEST_DIR/archive/usagewidget.db" "$TEST_DIR/archive/hardlink"
RESTORE_FILE="$TEST_DIR/hardlink.tar.gz"
tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" usagewidget.db hardlink
assert_rejected hardlink
rm "$TEST_DIR/archive/hardlink"

mkfifo "$TEST_DIR/archive/fifo"
RESTORE_FILE="$TEST_DIR/fifo.tar.gz"
tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" .
assert_rejected fifo

[[ $DEFAULT_BACKUP_DIR == /var/backups/usagewidget ]]
BACKUP_DIR="$TEST_DIR/backups"
for _ in fresh existing; do
  : >"$OPERATIONS"
  do_backup >"$TEST_DIR/output"
  grep -Fxq "install -d -m 0700 -o root -g root $BACKUP_DIR" "$OPERATIONS"
  [[ $(stat -c %a "$BACKUP_DIR") == 700 ]]
  chmod 0777 "$BACKUP_DIR"
done

# Two backups started in the same second must retain distinct database contents.
(
  date() { printf '20260719T000000Z\n'; }
  BACKUP_DIR="$TEST_DIR/same-second-backups"
  printf 'OTHER=fixture\n' >"$ENV_FILE"
  database "$DATA_DIR/usagewidget.db" first
  first_archive=$(do_backup)
  database "$DATA_DIR/usagewidget.db" second
  second_archive=$(do_backup)
  [[ $first_archive != "$second_archive" ]]
  [[ $(find "$BACKUP_DIR" -maxdepth 1 -type f -name 'usagewidget-*.tar.gz' | sort | tail -1) == "$second_archive" ]]
  command tar -xOzf "$first_archive" ./usagewidget.db >"$TEST_DIR/first.db"
  command tar -xOzf "$second_archive" ./usagewidget.db >"$TEST_DIR/second.db"
  [[ $(rows "$TEST_DIR/first.db") == first ]]
  [[ $(rows "$TEST_DIR/second.db") == second ]]
)

# A missing configured source must not create a database or an archive.
missing_db="$DATA_DIR/missing database.db"
printf 'DB_PATH="%s"\n' "$missing_db" >"$ENV_FILE"
BACKUP_DIR="$TEST_DIR/missing-backups"
if (do_backup) >"$TEST_DIR/output" 2>"$TEST_DIR/error"; then
  echo 'backup unexpectedly succeeded for a missing database' >&2
  exit 1
fi
[[ ! -e $missing_db ]]
[[ -z $(find "$BACKUP_DIR" -mindepth 1 -print -quit) ]]
[[ ! -s $TEST_DIR/output ]]
BACKUP_DIR="$TEST_DIR/backups"

# Exercise database selection with distinct contents at the default and custom paths.
for path_style in plain double single relative escaped unset empty; do
  configured_db="$TEST_DIR/custom database.db"
  case "$path_style" in
    plain) printf 'DB_PATH=%s\n' "$configured_db" ;;
    double) printf 'DB_PATH="%s"\n' "$configured_db" ;;
    single) printf "DB_PATH='%s'\n" "$configured_db" ;;
    relative) configured_db="$DATA_DIR/relative database.db"; printf 'DB_PATH="relative database.db"\n' ;;
    escaped) configured_db="$DATA_DIR/relative database.db"; printf '%s\n' 'DB_PATH=relative\ database.db' ;;
    unset) configured_db="$DATA_DIR/usagewidget.db"; printf 'OTHER=fixture\n' ;;
    empty) configured_db="$DATA_DIR/usagewidget.db"; printf 'DB_PATH=\n' ;;
  esac >"$ENV_FILE"
  cp "$ENV_FILE" "$TEST_DIR/expected-env"
  database "$DATA_DIR/usagewidget.db" obsolete
  database "$configured_db" configured 1
  do_backup >"$TEST_DIR/output"
  RESTORE_FILE=$(cat "$TEST_DIR/output")
  command tar -xOzf "$RESTORE_FILE" ./usagewidget.db >"$TEST_DIR/extracted.db"
  [[ $(rows "$TEST_DIR/extracted.db") == configured ]]

  # Restore keeps the receiving database destination when the paths match.
  database "$configured_db" changed
  (do_restore) >"$TEST_DIR/output" 2>&1
  [[ $(rows "$configured_db") == configured ]]
  cmp "$TEST_DIR/expected-env" "$ENV_FILE"
  if [[ $configured_db != "$DATA_DIR/usagewidget.db" ]]; then
    [[ $(rows "$DATA_DIR/usagewidget.db") == obsolete ]]
  fi
done

# A backup from a different installation must not change either data directory.
receiving_data="$TEST_DIR/receiving-data"
other_data="$TEST_DIR/other-data"
mkdir -p "$receiving_data" "$other_data"
for dir in "$receiving_data" "$other_data"; do
  database "$dir/usagewidget.db" existing
  for suffix in -wal -shm -journal; do
    printf 'sidecar fixture %s\n' "$suffix" >"$dir/usagewidget.db$suffix"
  done
done
printf 'DB_PATH="%s/usagewidget.db"\n' "$receiving_data" >"$ENV_FILE"
cp "$ENV_FILE" "$TEST_DIR/expected-env"
mkdir "$TEST_DIR/different-installation"
database "$TEST_DIR/different-installation/usagewidget.db" backup
printf 'DB_PATH="%s/usagewidget.db"\n' "$other_data" >"$TEST_DIR/different-installation/env"
RESTORE_FILE="$TEST_DIR/different-installation.tar.gz"
tar -czf "$RESTORE_FILE" -C "$TEST_DIR/different-installation" .
cp -a "$receiving_data" "$TEST_DIR/receiving-before"
cp -a "$other_data" "$TEST_DIR/other-before"
: >"$OPERATIONS"
restore_result
[[ $result != 0 ]]
grep -Fq 'backup database path does not match receiving installation' "$TEST_DIR/output"
! grep -Eq '^(systemctl|install) ' "$OPERATIONS"
diff -r "$TEST_DIR/receiving-before" "$receiving_data"
diff -r "$TEST_DIR/other-before" "$other_data"
cmp "$TEST_DIR/expected-env" "$ENV_FILE"
[[ $(cat "$RUNNING") == running ]]

# The database-only restore uses the receiving custom destination.
database "$TEST_DIR/current database.db" current
# Archives without an environment retain the current configured destination.
printf 'DB_PATH="%s/current database.db"\n' "$TEST_DIR" >"$ENV_FILE"
RESTORE_FILE="$TEST_DIR/database-only.tar.gz"
tar -czf "$RESTORE_FILE" -C "$TEST_DIR/archive" usagewidget.db
(do_restore) >"$TEST_DIR/output" 2>&1
[[ $(rows "$TEST_DIR/current database.db") == backup ]]

# The daemon's unversioned fixture must survive backup, restore and reopening.
legacy_db="$TEST_DIR/current database.db"
rm -f "$legacy_db"
sqlite3 "$legacy_db" <"$ROOT/server/testdata/legacy.sql"
do_backup >"$TEST_DIR/output"
RESTORE_FILE=$(cat "$TEST_DIR/output")
database "$legacy_db" replaced
MODE=legacy
restore_result
if [[ $result != 0 ]]; then cat "$TEST_DIR/output" >&2; exit 1; fi
[[ $(sqlite3 "$legacy_db" 'SELECT MAX(version) FROM schema_migrations') == 3 ]]
"$PREFIX/current/bin/usagewidgetd" --migrate-db "$legacy_db"
[[ $(sqlite3 "$legacy_db" "SELECT value FROM settings WHERE key='poll_interval_minutes'") == 15 ]]
[[ $(sqlite3 "$legacy_db" "SELECT apns_token || ':' || widget_token FROM devices WHERE device_id='phone'") == alert:widget ]]
[[ $(sqlite3 "$legacy_db" "SELECT count(*) FROM events WHERE event_key='danger:legacy'") == 1 ]]
[[ $(sqlite3 "$legacy_db" "SELECT payload FROM snapshots WHERE fetched_at='2026-07-19T00:00:00Z'") == '{}' ]]
[[ $(sqlite3 "$legacy_db" 'SELECT MAX(version) FROM schema_migrations') == 3 ]]

echo 'restore tests passed'
