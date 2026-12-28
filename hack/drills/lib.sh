#!/usr/bin/env bash
# Shared helpers for the fault-injection drills (hack/drills/*.sh).
# Runs on Linux/macOS and on Windows Git Bash (Docker Desktop + Python 3).

set -euo pipefail
# Stop Git Bash (MSYS) from rewriting container-side paths such as
# /tick-scheduler/election into C:/Program Files/Git/... before docker exec.
export MSYS_NO_PATHCONV=1

# Convert an MSYS path (/d/foo) to a Windows path (D:/foo) for Windows tools
# (python.exe) and docker.exe when MSYS path conversion is disabled.
wpath() {
  if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi
}

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COMPOSE_FILE="$(wpath "$ROOT/deploy/compose/docker-compose.yml")"
PROJECT="tick-drills"
DC=(docker compose -f "$COMPOSE_FILE" -p "$PROJECT")

WEB_A="http://127.0.0.1:18081"
WEB_B="http://127.0.0.1:18082"
WORKER_WEB_A="http://127.0.0.1:19101"
WORKER_WEB_B="http://127.0.0.1:19102"
CALLBACK="http://127.0.0.1:18080"          # from the host (drill scripts)
CALLBACK_INTERNAL="http://callback:18080"  # from worker containers (schedule callback.url)
EVIDENCE_BASE="$ROOT/hack/drills/evidence"
EVID=""

PY=""
for cand in python python3; do
  if command -v "$cand" >/dev/null 2>&1 && "$cand" -c 'import sys' >/dev/null 2>&1; then PY="$cand"; break; fi
done
[ -n "$PY" ] || { echo "no working python interpreter found" >&2; exit 1; }

dc() { "${DC[@]}" "$@"; }

now_utc() { date -u +"%Y-%m-%dT%H:%M:%S.%3NZ"; }
ts_sec() { "$PY" -c "import time;print(f'{time.time():.3f}')"; }
elapsed() { "$PY" -c "print(f'{float($2)-float($1):.3f}')"; }

log() {
  local line
  line="[$(now_utc)] $*"
  printf '%s\n' "$line"
  [ -n "$EVID" ] && printf '%s\n' "$line" >> "$EVID/timeline.log" || true
}

metric_sum() { # metric_sum <url> <metric-name>
  curl -fsS --max-time 3 "$1/metrics" 2>/dev/null | awk -v m="$2" '$1 ~ ("^" m) {s+=$2} END {printf "%.0f", s+0}'
}

leader_base() {
  if [ "$(metric_sum "$WEB_A" tick_scheduler_leader)" = "1" ]; then echo "$WEB_A"; else echo "$WEB_B"; fi
}
other_base() {
  if [ "$(leader_base)" = "$WEB_A" ]; then echo "$WEB_B"; else echo "$WEB_A"; fi
}
leader_instance() {
  if [ "$(leader_base)" = "$WEB_A" ]; then echo "scheduler-a"; else echo "scheduler-b"; fi
}
leader_container() { echo "${PROJECT}-$(leader_instance)-1"; }
container_of() { echo "${PROJECT}-$1-1"; }

psql_primary() { dc exec -T postgres-primary psql -U tick -d tick -At "$@"; }
psql_any() {
  dc exec -T postgres-primary psql -U tick -d tick -At -c "$1" 2>/dev/null \
    || dc exec -T postgres-replica psql -U tick -d tick -At -c "$1"
}

etcd_leader_key_for() { # etcd_leader_key_for <instance-id> [outfile]
  local out_json=""
  if [ -n "${2:-}" ]; then out_json="$2"; fi
  dc exec -T etcd0 etcdctl --endpoints=http://etcd0:2379 get --prefix /tick-scheduler/election -w json > "${out_json:-/dev/stdout}"
  if [ -n "$out_json" ]; then
    "$PY" - "$(wpath "$out_json")" "$1" <<'PY'
import base64, json, sys
d = json.load(open(sys.argv[1]))
for kv in d.get("kvs", []):
    if base64.b64decode(kv["value"]).decode() == sys.argv[2]:
        print(base64.b64decode(kv["key"]).decode())
        break
PY
  fi
}

create_once() { # create_once <api_base> <body_json> <idem_key> -> prints response body
  curl -fsS --max-time 5 -X POST "$1/v1/schedules" \
    -H 'Content-Type: application/json' -H "Idempotency-Key: $3" -d "$2"
}

execution_for_schedule() { # execution_for_schedule <api_base> <schedule_id>
  curl -fsS --max-time 5 "$1/v1/executions?schedule_id=$2" | "$PY" -c 'import sys,json; d=json.load(sys.stdin); print(d[0]["id"] if d else "")'
}

check_invariants() { # check_invariants <outfile>
  local out="$1"
  dc exec -T postgres-primary psql -U tick -d tick -At -F '|' -f - < "$ROOT/hack/drills/verify-invariants.sql" > "$out" 2>/dev/null \
    || dc exec -T postgres-replica psql -U tick -d tick -At -F '|' -f - < "$ROOT/hack/drills/verify-invariants.sql" > "$out"
  local bad
  bad=$(awk -F'|' '$2+0 > 0' "$out" | wc -l | tr -d ' ')
  if [ "$bad" != "0" ]; then
    log "INVARIANT VIOLATION: $(cat "$out")"
    return 1
  fi
  log "invariants OK: $(tr '\n' ';' < "$out")"
}

bootstrap_stack() { # bootstrap_stack <drill_id>
  local drill_id="$1"
  mkdir -p "$EVIDENCE_BASE/$drill_id"
  EVID="$EVIDENCE_BASE/$drill_id/$(date -u +%Y%m%dT%H%M%SZ)"
  mkdir -p "$EVID"
  echo "evidence: $EVID"
  : > "$EVID/timeline.log"
  log "resetting drill stack (docker compose down -v / up --build -d)"
  dc down -v --remove-orphans >/dev/null 2>&1 || true
  dc up -d --build > "$EVID/compose_up.log" 2>&1 || { log "compose up failed; see $EVID/compose_up.log"; tail -20 "$EVID/compose_up.log"; exit 1; }
  wait_stack_ready
}

wait_stack_ready() {
  log "waiting for 2 schedulers (1 leader), 2 workers registered, callback healthy"
  local deadline=$(( $(date +%s) + 180 ))
  while :; do
    if curl -fsS --max-time 2 "$WEB_A/healthz" >/dev/null 2>&1 \
      && curl -fsS --max-time 2 "$WEB_B/healthz" >/dev/null 2>&1 \
      && curl -fsS --max-time 2 "$WORKER_WEB_A/metrics" >/dev/null 2>&1 \
      && curl -fsS --max-time 2 "$WORKER_WEB_B/metrics" >/dev/null 2>&1 \
      && curl -fsS --max-time 2 "$CALLBACK/stats" >/dev/null 2>&1; then
      local leader workers
      leader=$(( $(metric_sum "$WEB_A" tick_scheduler_leader) + $(metric_sum "$WEB_B" tick_scheduler_leader) ))
      workers=$(metric_sum "$(leader_base)" tick_scheduler_registry_workers)
      if [ "$leader" = "1" ] && [ "$workers" = "2" ]; then
        log "stack ready: leader=$(leader_instance) workers=$workers"
        return 0
      fi
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "ERROR: stack not ready within timeout"
      dc ps -a | tee -a "$EVID/timeline.log" || true
      exit 1
    fi
    sleep 1
  done
}

assert_eq() { # assert_eq <desc> <got> <want>
  if [ "$2" != "$3" ]; then
    log "ASSERTION FAILED: $1: got '$2', want '$3'"
    exit 1
  fi
  log "assert ok: $1 = $2"
}
