#!/usr/bin/env bash
# Drill 01 - Scheduler leader failover.
#
# Deletes the leader's election key while an attempt is in flight (ACKed and
# running a slow callback with a 24s execution timeout). Expected:
#   * the old term context is canceled, all four leader loops exit;
#   * the other scheduler instance wins the election quickly;
#   * the new leader's reclaim CTE closes the old attempt at its exec_deadline
#     (exec_timeout) and retries with a larger fencing token, which succeeds;
#   * audit_events.actor_id distinguishes the scheduler instances before and
#     after the failover.
source "$(dirname "$0")/lib.sh"
bootstrap_stack "01-scheduler-leader-failover"

OLD_LEADER="$(leader_instance)"
OLD_BASE="$(leader_base)"
OTHER_BASE="$(other_base)"
OTHER_LEADER="$([ "$OLD_LEADER" = "scheduler-a" ] && echo scheduler-b || echo scheduler-a)"
OLD_CONTAINER="$(leader_container)"
log "initial leader: $OLD_LEADER; follower: $OTHER_LEADER"

curl -fsS "$OLD_BASE/metrics" > "$EVID/metrics_leader_before.prom"
curl -fsS "$OTHER_BASE/metrics" > "$EVID/metrics_follower_before.prom"

# Schedule a Once task 1s from now: the first /slow-once call sleeps 30s
# (> 24s timeout); the retry call returns 200 immediately.
RUNAT="$("$PY" -c "import datetime;print((datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=1)).strftime('%Y-%m-%dT%H:%M:%SZ'))")"
BODY="$(printf '{"name":"drill-01-leader-failover","kind":"once","timezone":"UTC","run_at":"%s","callback":{"method":"POST","url":"%s/slow-once"},"timeout_ms":24000,"max_attempts":2,"backoff":{"base_ms":500,"max_ms":2000}}' "$RUNAT" "$CALLBACK_INTERNAL")"
create_once "$OLD_BASE" "$BODY" "drill-01" > "$EVID/create_schedule.json"
SCHED_ID="$("$PY" -c "import json;print(json.load(open('$(wpath "$EVID/create_schedule.json")'))['id'])")"
log "created schedule id=$SCHED_ID (once at $RUNAT, timeout_ms=24000, max_attempts=2, callback=$CALLBACK_INTERNAL/slow-once)"

EXEC_ID=""
DEADLINE=$(( $(date +%s) + 20 ))
while :; do
  EXEC_ID="$(execution_for_schedule "$OLD_BASE" "$SCHED_ID")"
  if [ -n "$EXEC_ID" ]; then
    STATE="$(psql_any "SELECT status FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token DESC LIMIT 1")"
    [ "$STATE" = "running" ] && break
  fi
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then
    log "ERROR: attempt 1 never reached running (exec_id=$EXEC_ID state=${STATE:-none})"
    exit 1
  fi
  sleep 0.2
done
FENCE1="$(psql_any "SELECT fence_token FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token LIMIT 1")"
WORKER1="$(psql_any "SELECT worker_id FROM attempts WHERE fence_token=$FENCE1")"
ACK_AT="$(psql_any "SELECT to_char(ack_at AT TIME ZONE 'UTC','YYYY-MM-DD\"T\"HH24:MI:SS.MS\"Z\"') FROM attempts WHERE fence_token=$FENCE1")"
log "attempt 1 dispatched and ACKed: execution_id=$EXEC_ID fence_token=$FENCE1 worker=$WORKER1 ack_at=$ACK_AT"

# --- Fault injection: delete the leader key ---
LEADER_KEY="$(etcd_leader_key_for "$OLD_LEADER" "$EVID/etcd_election_before.json")"
if [ -z "$LEADER_KEY" ]; then
  log "ERROR: leader key for $OLD_LEADER not found in etcd"
  exit 1
fi
T_DELETE="$(ts_sec)"
dc exec -T etcd0 etcdctl --endpoints=http://etcd0:2379 del "$LEADER_KEY" > "$EVID/etcd_delete_leader.txt"
log "deleted leader key $LEADER_KEY (leader $OLD_LEADER loses leadership)"

# Wait for the follower to take over.
DEADLINE=$(( $(date +%s) + 15 ))
while [ "$(metric_sum "$OTHER_BASE" tick_scheduler_leader)" != "1" ]; do
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then
    log "ERROR: $OTHER_LEADER did not become leader within 15s"
    exit 1
  fi
  sleep 0.05
done
T_NEW="$(ts_sec)"
TAKEOVER="$(elapsed "$T_DELETE" "$T_NEW")"
log "new leader $OTHER_LEADER acquired the term in ${TAKEOVER}s after key deletion (resume baseline: 1.21s)"

# Old leader must stop its loops (term context canceled).
DEADLINE=$(( $(date +%s) + 10 ))
while :; do
  LOOPS="$(metric_sum "$OLD_BASE" tick_scheduler_loop_running)"
  LEADER_GAUGE="$(metric_sum "$OLD_BASE" tick_scheduler_leader)"
  [ "$LOOPS" = "0" ] && [ "$LEADER_GAUGE" = "0" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then
    log "ERROR: old leader loops still running (loops=$LOOPS leader=$LEADER_GAUGE)"
    exit 1
  fi
  sleep 0.05
done
log "old leader $OLD_LEADER term-bound loops all exited (loop_running=$LOOPS, leader=$LEADER_GAUGE)"

# Wait for the retry to succeed (attempt 1 reclaimed at deadline ~24s + backoff + callback).
DEADLINE=$(( $(date +%s) + 60 ))
while :; do
  ST="$(psql_any "SELECT status FROM executions WHERE id=$EXEC_ID")"
  [ "$ST" = "succeeded" ] || [ "$ST" = "failed" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then
    log "ERROR: execution $EXEC_ID did not finish within 60s (status=$ST)"
    exit 1
  fi
  sleep 0.25
done
log "execution $EXEC_ID final status=$ST"

# --- Evidence ---
psql_any "SELECT fence_token, attempt_no, status, worker_id, ack_at, exec_deadline, finished_at,
                 round(extract(epoch FROM (finished_at - exec_deadline)) * 1000) AS ms_after_deadline,
                 round(extract(epoch FROM (finished_at - ack_at))::numeric, 3) AS seconds_after_ack,
                 http_status, error_code, duration_ms
          FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token" > "$EVID/sql_attempts.txt" 2>&1 || true
psql_any "SELECT ev.id, to_char(ev.occurred_at AT TIME ZONE 'UTC','HH24:MI:SS.MS') AS at_utc, ev.actor_id, ev.fence_token, ev.event_type, ev.detail
          FROM audit_events ev WHERE ev.execution_id=$EXEC_ID ORDER BY ev.id" > "$EVID/sql_audit_events.txt" 2>&1 || true
psql_any "SELECT status, attempt_count, last_error, finished_at FROM executions WHERE id=$EXEC_ID" > "$EVID/sql_execution.txt" 2>&1 || true
curl -fsS "$OTHER_BASE/v1/executions/$EXEC_ID" > "$EVID/api_execution_final.json" || true
curl -fsS "$OTHER_BASE/v1/executions/$EXEC_ID/audit" > "$EVID/api_audit_final.json" || true
curl -fsS "$WEB_A/metrics" > "$EVID/metrics_a_after.prom" || true
curl -fsS "$WEB_B/metrics" > "$EVID/metrics_b_after.prom" || true
dc logs --no-color scheduler-a scheduler-b > "$EVID/scheduler_logs.txt" 2>&1 || true
dc logs --no-color worker-a worker-b > "$EVID/worker_logs.txt" 2>&1 || true
dc logs --no-color callback > "$EVID/callback_logs.txt" 2>&1 || true

# --- Assertions ---
assert_eq "final execution status" "$ST" "succeeded"
ATTEMPTS="$(psql_any "SELECT count(*) FROM attempts WHERE execution_id=$EXEC_ID")"
assert_eq "attempts for execution" "$ATTEMPTS" "2"
A1_STATUS="$(psql_any "SELECT status FROM attempts WHERE fence_token=$FENCE1")"
assert_eq "attempt 1 status" "$A1_STATUS" "exec_timeout"
FENCE2="$(psql_any "SELECT fence_token FROM attempts WHERE execution_id=$EXEC_ID ORDER BY fence_token DESC LIMIT 1")"
A2_STATUS="$(psql_any "SELECT status FROM attempts WHERE fence_token=$FENCE2")"
assert_eq "attempt 2 status" "$A2_STATUS" "succeeded"
if [ "$FENCE2" -le "$FENCE1" ]; then log "ERROR: fence token did not increase: $FENCE1 -> $FENCE2"; exit 1; fi
log "fencing token increased: attempt1=$FENCE1 -> attempt2=$FENCE2"
A2_WORKER="$(psql_any "SELECT worker_id FROM attempts WHERE fence_token=$FENCE2")"
log "attempt 2 executed by worker=$A2_WORKER (attempt 1 was on $WORKER1)"
LATE_MS="$(psql_any "SELECT round(extract(epoch FROM (finished_at - exec_deadline)) * 1000) FROM attempts WHERE fence_token=$FENCE1")"
SECONDS_AFTER_ACK="$(psql_any "SELECT round(extract(epoch FROM (finished_at - ack_at))::numeric, 3) FROM attempts WHERE fence_token=$FENCE1")"
log "attempt 1 reclaimed: ${SECONDS_AFTER_ACK}s after ACK, ${LATE_MS}ms after its 24s exec_deadline (resume baseline: 24.3s after ack)"
if [ "${LATE_MS%.*}" -lt 0 ] || [ "${LATE_MS%.*}" -gt 2000 ]; then
  log "ERROR: reclaim happened too far from exec_deadline (${LATE_MS}ms)"; exit 1
fi
OLD_ACTOR="$(psql_any "SELECT actor_id FROM audit_events WHERE execution_id=$EXEC_ID AND event_type='attempt.acked' AND fence_token=$FENCE1 ORDER BY id LIMIT 1")"
NEW_ACTOR="$(psql_any "SELECT actor_id FROM audit_events WHERE execution_id=$EXEC_ID AND event_type='attempt.exec_timeout' AND fence_token=$FENCE1 ORDER BY id LIMIT 1")"
SUCCESS_ACTOR="$(psql_any "SELECT actor_id FROM audit_events WHERE execution_id=$EXEC_ID AND event_type='execution.succeeded' ORDER BY id DESC LIMIT 1")"
assert_eq "ACK recorded by old leader" "$OLD_ACTOR" "$OLD_LEADER"
assert_eq "reclaim recorded by new leader" "$NEW_ACTOR" "$OTHER_LEADER"
assert_eq "success recorded by new leader" "$SUCCESS_ACTOR" "$OTHER_LEADER"
FENCE_AUDIT="$(psql_any "SELECT count(*) FROM audit_events WHERE execution_id=$EXEC_ID AND event_type='execution.retry_scheduled'")"
assert_eq "retry audit events" "$FENCE_AUDIT" "1"

check_invariants "$EVID/sql_invariants.txt"

cat > "$EVID/summary.md" <<EOF
# Drill 01 - Scheduler leader failover

- Date (UTC): $(date -u +"%Y-%m-%dT%H:%M:%SZ")
- Initial leader: \`$OLD_LEADER\` (container \`$OLD_CONTAINER\`)
- Fault injected: deleted etcd election key \`$LEADER_KEY\`
- Takeover time by \`$OTHER_LEADER\`: **${TAKEOVER}s** (resume baseline 1.21s)
- Old leader loops after term loss: loop_running=$LOOPS, leader=$LEADER_GAUGE
- Execution: id=$EXEC_ID, final status=$ST, attempts=$ATTEMPTS
- Attempt 1: fence_token=$FENCE1, worker=$WORKER1, status=$A1_STATUS, reclaimed ${SECONDS_AFTER_ACK}s after ACK / ${LATE_MS}ms after the 24s exec_deadline (resume baseline 24.3s)
- Attempt 2: fence_token=$FENCE2 (> $FENCE1), worker=$A2_WORKER, status=$A2_STATUS
- Audit actor_id: ACK by \`$OLD_ACTOR\`, reclaim by \`$NEW_ACTOR\`, success by \`$SUCCESS_ACTOR\`
- Invariants: see \`sql_invariants.txt\` (all violations = 0)
EOF
log "drill 01 finished; summary: $EVID/summary.md"
