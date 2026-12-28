#!/bin/bash
# Entrypoint of the streaming-replica container used in the PostgreSQL
# primary switchover drill. On first start it clones the primary with
# pg_basebackup -R; afterwards it simply starts postgres so a promoted
# replica survives a container restart.
set -euo pipefail

PGDATA="${PGDATA:-/var/lib/postgresql/data/pgdata}"
PRIMARY_HOST="${PRIMARY_HOST:-postgres-primary}"
PRIMARY_PORT="${PRIMARY_PORT:-5432}"
REPL_USER="${REPL_USER:-replicator}"
REPL_PASSWORD="${REPL_PASSWORD:-replicator}"

if [ ! -s "$PGDATA/PG_VERSION" ]; then
  mkdir -p "$PGDATA"
  chmod 0700 "$PGDATA"
  export PGPASSWORD="$REPL_PASSWORD"
  echo "replica: waiting for primary at ${PRIMARY_HOST}:${PRIMARY_PORT} ..."
  until pg_isready -h "$PRIMARY_HOST" -p "$PRIMARY_PORT" -U "$REPL_USER" >/dev/null 2>&1; do
    sleep 1
  done
  echo "replica: cloning primary with pg_basebackup ..."
  until pg_basebackup -h "$PRIMARY_HOST" -p "$PRIMARY_PORT" -U "$REPL_USER" \
        -D "$PGDATA" -Fp -Xs -P -R --checkpoint=fast; do
    echo "replica: pg_basebackup failed, retrying ..."
    find "$PGDATA" -mindepth 1 -delete || true
    sleep 1
  done
  # pg_basebackup -R may omit the password; write it so the standby can
  # reconnect without a .pgpass file.
  if ! grep -q "password=" "$PGDATA/postgresql.auto.conf"; then
    echo "primary_conninfo = 'host=${PRIMARY_HOST} port=${PRIMARY_PORT} user=${REPL_USER} password=${REPL_PASSWORD} application_name=replica'"
  fi
  echo "replica: base backup complete"
fi

# This script runs as root (like the official entrypoint); postgres refuses to
# run as root, so hand the data directory to the postgres user and drop
# privileges with gosu.
chown -R postgres:postgres "$PGDATA"
exec gosu postgres postgres -c hot_standby=on
