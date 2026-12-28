#!/usr/bin/env bash
# Drill 02 - Worker kill (SIGKILL) while an attempt is running.
#
# The worker is killed with docker kill while its callback is in flight.
# Expected:
#   * the worker's 5s etcd lease expires and the worker disappears from the
#     registry (leader gauge registry_workers 2 -> 1);
#   * the attempt is reclaimed by the reclaim CTE as exec_timeout at its
#     exec_deadline;
#   * the retry is dispatched to the surviving worker with a larger fencing
#     token and succeeds.
source "$(dirname "$0")/lib.sh"
bootstrap_stack "02-worker-kill"

LEADER="$(leader_instance)"
LEADER_BASE="$(leader_base)"
log "leader: $LEADER"

RUNAT="$("$PY" -c "import datetime;print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=1)).strftime('%Y-%m-%dT%H:%M:%SZ'))")"
BODY="$(printf '{"name":"drill-02-worker-kill","kind":"once","timezone":"UTC","run_at":"%s","callback":{"method":"POST","url":"%s/slow-once"},"timeout_ms":10000,"max_attempts":2,"backoff":{"base_ms":300,"max_ms":1000}}' "$RUNAT" "$CALLBACK_INTERNAL")"
create_once "$LEADER_BASE" "$BODY" "drill-02" > "$EVID/create_schedule.json"
SCHED_ID="$("$PY" -c "import json;print(json.load(open('$(wpath "$EVID/create_schedule.json")'))['id'])")"
log "created schedule id=$SCHED_ID (timeout_ms=10000, max_attempts=2, callback=$CALLBACK_INTERNAL/slow-once)"

EXEC_ID=""
DEADLINE=$(( $(date +%s) + 20 ))
while :; do
  EXEC_ID="$(execution_for_schedule "$LEADER_BASE" "$SCHED_ID")"
  if [ -n "$EXEC_ID" ]; then
    STATE="$(psql_any "SELECT status FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token DESC LIMIT 1")"
    [ "$STATE" = "running" ] && break
  fi
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: attempt never reached running (state=${STATE:-none})"; exit 1; fi
  sleep 0.1
done

# Wait until the callback request actually reached the callback server.
DEADLINE=$(( $(date +%s) + 5 ))
while :; do
  STATS="$(curl -fsS "$CALLBACK/stats")"
  echo "$STATS" | grep -q '"slow_once": [1-9]' && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: slow callback never started ($STATS)"; exit 1; fi
  sleep 0.05
done

FENCE1="$(psql_any "SELECT fence_token FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token LIMIT 1")"
DEAD_WORKER="$(psql_any "SELECT worker_id FROM attempts WHERE fence_token=$FENCE1")"
SURVIVOR="$([ "$DEAD_WORKER" = "worker-a" ] && echo worker-b || echo worker-a)"
ACK_AT="$(psql_any "SELECT to_char(ack_at AT TIME ZONE 'UTC','YYYY-MM-DD\"T\"HH24:MI:SS.MS\"Z\"') FROM attempts WHERE fence_token=$FENCE1")"
log "attempt 1 running: execution_id=$EXEC_ID fence_token=$FENCE1 worker=$DEAD_WORKER ack_at=$ACK_AT; callback is sleeping"
log "worker registry before kill: workers=$(metric_sum "$LEADER_BASE" tick_scheduler_registry_workers)"

# --- Fault injection: SIGKILL the worker container ---
T_KILL="$(ts_sec)"
dc kill "$DEAD_WORKER" > "$EVID/docker_kill.txt" 2>&1
EXIT_CODE="$(docker inspect --format '{{.State.ExitCode}}' "$(container_of "$DEAD_WORKER")" 2>/dev/null || echo unknown)"
log "docker kill $DEAD_WORKER sent (SIGKILL); container exit code=$EXIT_CODE"

# Wait for the etcd lease key to expire (5s TTL).
DEADLINE=$(( $(date +%s) + 15 ))
while :; do
  LEFT="$(dc exec -T etcd0 etcdctl --endpoints=http://etcd0:2379 get "/tick-scheduler/workers/$DEAD_WORKER" --print-value-only 2>/dev/null | tr -d '\r\n ')"
  [ -z "$LEFT" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: worker key still present after 15s"; exit 1; fi
  sleep 0.1
done
T_LEASE="$(ts_sec)"
LEASE_EXPIRY="$(elapsed "$T_KILL" "$T_LEASE")"
log "etcd worker key /tick-scheduler/workers/$DEAD_WORKER expired ${LEASE_EXPIRY}s after kill (lease TTL 5s)"

DEADLINE=$(( $(date +%s) + 10 ))
while :; do
  W="$(metric_sum "$LEADER_BASE" tick_scheduler_registry_workers)"
  [ "$W" = "1" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: registry gauge did not drop to 1 (got $W)"; exit 1; fi
  sleep 0.05
done
T_REG="$(ts_sec)"
REG_DROP="$(elapsed "$T_KILL" "$T_REG")"
log "leader registry dropped to workers=$W ${REG_DROP}s after kill"

# Wait for the execution to finish.
DEADLINE=$(( $(date +%s) + 30 ))
while :; do
  ST="$(psql_any "SELECT status FROM executions WHERE id=$EXEC_ID")"
  [ "$ST" = "succeeded" ] || [ "$ST" = "failed" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: execution did not finish (status=$ST)"; exit 1; fi
  sleep 0.2
done
log "execution $EXEC_ID final status=$ST"

# --- Evidence ---
psql_any "SELECT fence_token, attempt_no, status, worker_id, ack_at, exec_deadline, finished_at,
                 round(extract(epoch FROM (finished_at - exec_deadline)) * 1000) AS ms_after_deadline,
                 error_code, duration_ms
          FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token" > "$EVID/sql_attempts.txt" 2>&1 || true
psql_any "SELECT ev.id, to_char(ev.occurred_at AT TIME ZONE 'UTC','HH24:MI:SS.MS') AS at_utc, ev.actor_id, ev.fence_token, ev.event_type, ev.detail
          FROM audit_events ev WHERE ev.execution_id=$EXEC_ID ORDER BY ev.id" > "$EVID/sql_audit_events.txt" 2>&1 || true
dc ps -a > "$EVID/compose_ps_after.txt" 2>&1 || true
curl -fsS "$LEADER_BASE/metrics" > "$EVID/metrics_leader_after.prom" || true
dc logs --no-color "$DEAD_WORKER" > "$EVID/worker_killed_logs.txt" 2>&1 || true
dc logs --no-color "$SURVIVOR" > "$EVID/worker_survivor_logs.txt" 2>&1 || true
dc logs --no-color "$LEADER" > "$EVID/leader_logs.txt" 2>&1 || true

# --- Assertions ---
assert_eq "final execution status" "$ST" "succeeded"
assert_eq "attempts for execution" "$(psql_any "SELECT count(*) FROM attempts WHERE execution_id=$EXEC_ID")" "2"
A1_STATUS="$(psql_any "SELECT status FROM attempts WHERE fence_token=$FENCE1")"
assert_eq "attempt 1 status" "$A1_STATUS" "exec_timeout"
FENCE2="$(psql_any "SELECT fence_token FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token DESC LIMIT 1")"
A2_STATUS="$(psql_any "SELECT status FROM attempts WHERE fence_token=$FENCE2")"
A2_WORKER="$(psql_any "SELECT worker_id FROM attempts WHERE fence_token=$FENCE2")"
assert_eq "attempt 2 status" "$A2_STATUS" "succeeded"
assert_eq "attempt 2 ran on the surviving worker" "$A2_WORKER" "$SURVIVOR"
if [ "$FENCE2" -le "$FENCE1" ]; then log "ERROR: fence token did not increase: $FENCE1 -> $FENCE2"; exit 1; fi
log "fencing token increased: attempt1=$FENCE1 ($DEAD_WORKER) -> attempt2=$FENCE2 ($A2_WORKER)"

check_invariants "$EVID/sql_invariants.txt"

cat > "$EVID/summary.md" <<EOF
# Drill 02 - Worker kill (SIGKILL)

- Date (UTC): $(date -u +"%Y-%m-%dT%H:%M:%SZ")
- Leader: \`$LEADER\`
- Fault injected: \`docker compose kill $DEAD_WORKER\` (SIGKILL) while its callback was in flight; container exit code $EXIT_CODE
- Worker etcd key expired **${LEASE_EXPIRY}s** after kill (5s lease); leader registry dropped to 1 worker after ${REG_DROP}s
- Execution: id=$EXEC_ID, final status=$ST, attempts=2
- Attempt 1: fence_token=$FENCE1, worker=$DEAD_WORKER, status=$A1_STATUS (reclaimed at exec_deadline)
- Attempt 2: fence_token=$FENCE2 (> $FENCE1), worker=$A2_WORKER (survivor), status=$A2_STATUS
- Invariants: see \`sql_invariants.txt\` (all violations = 0)
EOF
log "drill 02 finished; summary: $EVID/summary.md"
