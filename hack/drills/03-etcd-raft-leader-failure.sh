#!/usr/bin/env bash
# Drill 03 - etcd Raft leader failure.
#
# Kills the etcd member that is currently the Raft leader of the 3-node
# cluster. Expected:
#   * the two surviving members elect a new Raft leader;
#   * schedulers/workers reconnect to the surviving endpoints and keep
#     serving (or re-campaign if their lease was lost);
#   * a schedule created before the fault and one created after it both
#     succeed, the worker registry is complete again and invariants hold.
source "$(dirname "$0")/lib.sh"
bootstrap_stack "03-etcd-raft-leader-failure"

LEADER="$(leader_instance)"
LEADER_BASE="$(leader_base)"

# raft_info <status-json> [member-map-json]: prints "<leader-host> <raftTerm> <leader-member-id>".
# The member map is built from an earlier full-cluster status listing so a
# single-member query after the fault is enough to resolve the new leader.
raft_info() {
  "$PY" - "$(wpath "$1")" "$(wpath "${2:-$1}")" <<'PY'
import json, sys
after = json.load(open(sys.argv[1]))
before = json.load(open(sys.argv[2]))
id2host = {}
for item in before:
    st = item.get("Status") or {}
    mid = (st.get("header") or {}).get("member_id")
    ep = item.get("Endpoint", "")
    if mid and ep:
        id2host[mid] = ep.split("://", 1)[-1].split(":", 1)[0]
leader_id = 0
term = 0
for item in after:
    st = item.get("Status") or {}
    if st.get("leader"):
        leader_id = st["leader"]
        term = st.get("raftTerm", 0)
        break
print(id2host.get(leader_id, "unknown"), term, leader_id)
PY
}

dc exec -T etcd0 etcdctl --endpoints=http://etcd0:2379 endpoint status --cluster -w json > "$EVID/etcd_status_before.json"
read -r RAFT_LEADER RAFT_TERM_BEFORE RAFT_LEADER_ID < <(raft_info "$EVID/etcd_status_before.json")
log "scheduler leader: $LEADER; etcd raft leader: $RAFT_LEADER (member $RAFT_LEADER_ID, term $RAFT_TERM_BEFORE)"

SURVIVORS=()
for m in etcd0 etcd1 etcd2; do [ "$m" != "$RAFT_LEADER" ] && SURVIVORS+=("$m"); done
CTL="${SURVIVORS[0]}"
EPS="http://${SURVIVORS[0]}:2379,http://${SURVIVORS[1]}:2379"
log "surviving etcd members: ${SURVIVORS[*]}"

curl -fsS "$WEB_A/metrics" > "$EVID/metrics_a_before.prom"
curl -fsS "$WEB_B/metrics" > "$EVID/metrics_b_before.prom"

# Schedule created BEFORE the fault, due 3s from now (fires during/after failover).
RUNAT_PRE="$("$PY" -c "import datetime;print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=3)).strftime('%Y-%m-%dT%H:%M:%SZ'))")"
BODY_PRE="$(printf '{"name":"drill-03-before-fault","kind":"once","timezone":"UTC","run_at":"%s","callback":{"method":"POST","url":"%s/ok"},"timeout_ms":3000,"max_attempts":3,"backoff":{"base_ms":300,"max_ms":1000}}' "$RUNAT_PRE" "$CALLBACK_INTERNAL")"
create_once "$LEADER_BASE" "$BODY_PRE" "drill-03-before" > "$EVID/create_before.json"
SCHED_PRE="$("$PY" -c "import json;print(json.load(open('$(wpath "$EVID/create_before.json")'))['id'])")"
log "created pre-fault schedule id=$SCHED_PRE (fires at $RUNAT_PRE)"

# --- Fault injection: kill the etcd Raft leader member ---
T_KILL="$(ts_sec)"
dc kill "$RAFT_LEADER" > "$EVID/docker_kill.txt" 2>&1
EXIT_CODE="$(docker inspect --format '{{.State.ExitCode}}' "$(container_of "$RAFT_LEADER")" 2>/dev/null || echo unknown)"
log "killed etcd Raft leader container $RAFT_LEADER (exit code $EXIT_CODE)"

# Wait until the surviving members report a NEW Raft leader.
NEW_RAFT_LEADER=""
NEW_TERM=""
DEADLINE=$(( $(date +%s) + 30 ))
while :; do
  if dc exec -T "$CTL" etcdctl --endpoints="$EPS" endpoint status -w json > "$EVID/etcd_status_after.json" 2>/dev/null; then
    read -r NEW_RAFT_LEADER NEW_TERM NEW_ID < <(raft_info "$EVID/etcd_status_after.json" "$EVID/etcd_status_before.json" || true)
    if [ -n "${NEW_RAFT_LEADER:-}" ] && [ "$NEW_RAFT_LEADER" != "unknown" ] && [ "$NEW_RAFT_LEADER" != "$RAFT_LEADER" ]; then
      break
    fi
  fi
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: no new etcd Raft leader within 30s"; exit 1; fi
  sleep 0.1
done
T_NEW="$(ts_sec)"
RAFT_FAILOVER="$(elapsed "$T_KILL" "$T_NEW")"
log "new etcd Raft leader: $NEW_RAFT_LEADER (term $NEW_TERM, was $RAFT_LEADER term $RAFT_TERM_BEFORE) elected in ${RAFT_FAILOVER}s"

# Wait for the control plane to be healthy again: exactly one scheduler leader, 2 workers registered.
DEADLINE=$(( $(date +%s) + 30 ))
LEADER_BASE_NOW=""
while :; do
  LA="$(curl -fsS --max-time 2 "$WEB_A/metrics" 2>/dev/null | awk '$1=="tick_scheduler_leader"{print $2}')" || true
  LB="$(curl -fsS --max-time 2 "$WEB_B/metrics" 2>/dev/null | awk '$1=="tick_scheduler_leader"{print $2}')" || true
  if [ "${LA:-0}" = "1" ]; then LEADER_BASE_NOW="$WEB_A"; fi
  if [ "${LB:-0}" = "1" ]; then LEADER_BASE_NOW="$WEB_B"; fi
  if [ -n "$LEADER_BASE_NOW" ]; then
    W="$(metric_sum "$LEADER_BASE_NOW" tick_scheduler_registry_workers)"
    [ "$W" = "2" ] && break
  fi
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: control plane did not recover (leader base='$LEADER_BASE_NOW' workers='${W:-?}')"; exit 1; fi
  sleep 0.2
done
T_RECOVER="$(ts_sec)"
RECOVERY="$(elapsed "$T_KILL" "$T_RECOVER")"
log "control plane healthy again after ${RECOVERY}s: leader=$( [ "$LEADER_BASE_NOW" = "$WEB_A" ] && echo scheduler-a || echo scheduler-b ), workers=$W"

# Schedule created AFTER the fault must be dispatched and succeed.
RUNAT_POST="$("$PY" -c "import datetime;print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=1)).strftime('%Y-%m-%dT%H:%M:%SZ'))")"
BODY_POST="$(printf '{"name":"drill-03-after-fault","kind":"once","timezone":"UTC","run_at":"%s","callback":{"method":"POST","url":"%s/ok"},"timeout_ms":3000,"max_attempts":3,"backoff":{"base_ms":300,"max_ms":1000}}' "$RUNAT_POST" "$CALLBACK_INTERNAL")"
create_once "$LEADER_BASE_NOW" "$BODY_POST" "drill-03-after" > "$EVID/create_after.json"
SCHED_POST="$("$PY" -c "import json;print(json.load(open('$(wpath "$EVID/create_after.json")'))['id'])")"
log "created post-fault schedule id=$SCHED_POST (fires at $RUNAT_POST)"

wait_succeeded() { # wait_succeeded <sched_id> <timeout_s>
  local sid="$1" timeout="$2" deadline=$(( $(date +%s) + $2 )) st
  while :; do
    st="$(psql_any "SELECT status FROM executions WHERE schedule_id=$sid ORDER BY id DESC LIMIT 1")"
    [ "$st" = "succeeded" ] && { echo "$st"; return 0; }
    [ "$st" = "failed" ] && { echo "$st"; return 1; }
    [ "$(date +%s)" -ge "$deadline" ] && { echo "${st:-none}"; return 1; }
    sleep 0.2
  done
}
ST_PRE="$(wait_succeeded "$SCHED_PRE" 20)" || { log "ERROR: pre-fault schedule did not succeed (status=$ST_PRE)"; exit 1; }
ST_POST="$(wait_succeeded "$SCHED_POST" 20)" || { log "ERROR: post-fault schedule did not succeed (status=$ST_POST)"; exit 1; }
log "pre-fault schedule execution: $ST_PRE; post-fault schedule execution: $ST_POST"

# --- Evidence ---
psql_any "SELECT id, schedule_id, status, attempt_count, last_error, finished_at FROM executions ORDER BY id" > "$EVID/sql_executions.txt" 2>&1 || true
psql_any "SELECT fence_token, execution_id, attempt_no, status, worker_id, error_code, duration_ms FROM attempts ORDER BY fence_token" > "$EVID/sql_attempts.txt" 2>&1 || true
psql_any "SELECT ev.id, to_char(ev.occurred_at AT TIME ZONE 'UTC','HH24:MI:SS.MS') AS at_utc, ev.actor_id, ev.execution_id, ev.fence_token, ev.event_type
          FROM audit_events ev ORDER BY ev.id" > "$EVID/sql_audit_events.txt" 2>&1 || true
curl -fsS "$WEB_A/metrics" > "$EVID/metrics_a_after.prom" || true
curl -fsS "$WEB_B/metrics" > "$EVID/metrics_b_after.prom" || true
dc logs --no-color scheduler-a scheduler-b > "$EVID/scheduler_logs.txt" 2>&1 || true
dc logs --no-color worker-a worker-b > "$EVID/worker_logs.txt" 2>&1 || true
dc logs --no-color "$RAFT_LEADER" > "$EVID/etcd_killed_logs.txt" 2>&1 || true
dc ps -a > "$EVID/compose_ps_after.txt" 2>&1 || true

# --- Assertions ---
if [ "$NEW_RAFT_LEADER" = "$RAFT_LEADER" ] || [ "$NEW_RAFT_LEADER" = "unknown" ]; then
  log "ERROR: raft leader did not change ($RAFT_LEADER -> $NEW_RAFT_LEADER)"; exit 1
fi
assert_eq "pre-fault schedule execution" "$ST_PRE" "succeeded"
assert_eq "post-fault schedule execution" "$ST_POST" "succeeded"
if [ "$NEW_TERM" -le "$RAFT_TERM_BEFORE" ]; then log "ERROR: raft term did not advance ($RAFT_TERM_BEFORE -> $NEW_TERM)"; exit 1; fi
log "etcd raft term advanced: $RAFT_TERM_BEFORE -> $NEW_TERM"

# Did the scheduler lose its election lease? Record either outcome as evidence.
ACQ_BEFORE="$(cat "$EVID/metrics_a_before.prom" "$EVID/metrics_b_before.prom" | awk '$1 ~ /^tick_scheduler_term_changes_total\{reason="acquired"\}/ {s+=$2} END{print s+0}')"
ACQ_AFTER="$(cat "$EVID/metrics_a_after.prom" "$EVID/metrics_b_after.prom" | awk '$1 ~ /^tick_scheduler_term_changes_total\{reason="acquired"\}/ {s+=$2} END{print s+0}')"
TERM_CHANGED="no"
if [ "$ACQ_AFTER" -gt "$ACQ_BEFORE" ]; then TERM_CHANGED="yes ($ACQ_BEFORE -> $ACQ_AFTER acquisitions across both schedulers)"; fi
log "scheduler leadership terms changed during etcd failover: $TERM_CHANGED"
RESYNC_AFTER="$(cat "$EVID/metrics_a_after.prom" "$EVID/metrics_b_after.prom" | awk '$1 ~ /^tick_scheduler_registry_resync_total/ {s+=$2} END{print s+0}')"
log "registry resyncs observed on schedulers after failover: ${RESYNC_AFTER:-0}"

check_invariants "$EVID/sql_invariants.txt"

cat > "$EVID/summary.md" <<EOF
# Drill 03 - etcd Raft leader failure

- Date (UTC): $(date -u +"%Y-%m-%dT%H:%M:%SZ")
- Scheduler leader: \`$LEADER\`
- Fault injected: \`docker compose kill $RAFT_LEADER\` (the Raft leader of the 3-node etcd cluster); container exit code $EXIT_CODE
- New Raft leader: \`$NEW_RAFT_LEADER\`, term $RAFT_TERM_BEFORE -> $NEW_TERM, elected in **${RAFT_FAILOVER}s**
- Control plane healthy again (1 scheduler leader + 2 registered workers) after ${RECOVERY}s
- Scheduler leadership term changed by the failover: $TERM_CHANGED
- Pre-fault schedule execution: $ST_PRE; post-fault schedule execution: $ST_POST
- Invariants: see \`sql_invariants.txt\` (all violations = 0)
EOF
log "drill 03 finished; summary: $EVID/summary.md"
