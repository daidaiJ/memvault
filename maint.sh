#!/usr/bin/env bash
# Nightly maintenance through the daemon's own HTTP surface.
set -u
DIR=${MEMVAULT_DIR:-/var/lib/memvault}
ADDR=${MEMVAULT_ADDR:-http://127.0.0.1:8342}
op() { curl -sS --max-time 300 -X GET "$ADDR/v1/maint?op=$1" -H "X-Memvault-Tenant: $2"; echo; }

for db in "$DIR"/tenants/*.db; do
  [ -e "$db" ] || continue
  tenant=$(basename "$db" .db)
  echo "== $tenant"
  op expire "$tenant"
  op optimize "$tenant"
  op checkpoint "$tenant"
  op vacuum "$tenant"
done
