#!/usr/bin/env bash
# Upgrade a Debian install in place: stop, back up, rebuild additive schema
# and the memory_tags relation, then restart. Safe to run repeatedly.
#
#   sudo ./migrate.sh
#   sudo BIN=/usr/local/bin/memvault DIR=/var/lib/memvault ./migrate.sh
set -euo pipefail

BIN=${BIN:-/usr/local/bin/memvault}
DIR=${DIR:-/var/lib/memvault}
SERVICE=${SERVICE:-memvault}
BACKUP_DIR=${BACKUP_DIR:-/var/backups/memvault}
RUN_USER=${RUN_USER:-memvault}

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root: sudo $0" >&2
  exit 1
fi
if [ ! -x "$BIN" ]; then
  echo "binary not found: $BIN" >&2
  exit 1
fi
if [ ! -d "$DIR" ]; then
  echo "data directory not found: $DIR" >&2
  exit 1
fi

was_active=0
if systemctl is-active --quiet "$SERVICE"; then
  was_active=1
fi

restart() {
  if [ "$was_active" -eq 1 ]; then
    systemctl start "$SERVICE"
  fi
}
trap restart EXIT

if [ "$was_active" -eq 1 ]; then
  echo "== stopping $SERVICE"
  systemctl stop "$SERVICE"
fi

mkdir -p "$BACKUP_DIR"
stamp=$(date -u +%Y%m%dT%H%M%SZ)
backup="$BACKUP_DIR/memvault-$stamp.tar.gz"
echo "== backing up $DIR to $backup"
tar -C "$(dirname "$DIR")" -czf "$backup" "$(basename "$DIR")"
chmod 600 "$backup"

# The service user must own any file the migration creates; running as root
# would leave root-owned WAL/SHM files that the daemon cannot reopen.
if id "$RUN_USER" >/dev/null 2>&1; then
  echo "== migrating as $RUN_USER"
  runuser -u "$RUN_USER" -- "$BIN" -dir "$DIR" -migrate
else
  echo "== migrating as $(id -un) (user $RUN_USER not found)"
  "$BIN" -dir "$DIR" -migrate
fi

echo "== migration complete; backup kept at $backup"
if [ "$was_active" -eq 1 ]; then
  echo "== starting $SERVICE"
else
  echo "== $SERVICE was not running; leaving it stopped"
fi
