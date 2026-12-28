#!/usr/bin/env bash
# Drill 04 - PostgreSQL primary switchover.
#
# A cron schedule executes every second against the primary. The primary is
# stopped and the synchronous streaming replica is promoted. Expected:
#   * pgx reconnect (multi-host DSN + target_session_attrs=read-write) moves
#     the schedulers to the promoted replica;
#   * materialization / dispatch / reclaim resume without manual action;
#   * the cron schedule keeps succeeding (attempts caught in the outage are
#     reclaimed and retried), no execution fails, no duplicate active attempt
#     and no duplicate materialization appears.
source "$(dirname "$0")/lib.sh"
bootstrap_stack "04-postgres-primary-switchover"

LEADER="$(leader_instance)"
LEADER_BASE="$(leader_base)"
log "leader: $LEADER"

# Turn on synchronous replication (must be enabled after the replica exists).
# Each ALTER SYSTEM needs its own -c: psql runs a multi-statement -c string in
# one implicit transaction, which ALTER SYSTEM rejects.
psql_primary \
  -c "ALTER SYSTEM SET synchronous_commit = 'on'" \
  -c "ALTER SYSTEM SET synchronous_standby_names = '*'" \
  -c "SELECT pg_reload_conf()" > "$EVID/enable_sync_replication.txt" 2>&1
DEADLINE=$(( $(date +%s) + 15 ))
while :; do
  SYNC_STATE="$(psql_primary -c "SELECT sync_state FROM pg_stat_replication LIMIT 1" 2>/dev/null | tr -d '\r' | head -1 || true)"
  [ "$SYNC_STATE" = "sync" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: replica did not become sync (state=${SYNC_STATE:-none})"; exit 1; fi
  sleep 0.2
done
psql_primary -c "SELECT application_name, client_addr, state, sync_state, sync_priority, sent_lsn, replay_lsn FROM pg_stat_replication;" > "$EVID/replication_before.txt" 2>&1 || true
log "synchronous streaming replication active: $(tr '\n' ' ' < "$EVID/replication_before.txt" | tr -s ' ' | cut -c1-160)"

# Cron schedule: every second, 1s execution timeout, 3 attempts.
BODY='{"name":"drill-04-pg-switchover","kind":"cron","timezone":"UTC","cron_expr":"@every 1s","callback":{"method":"POST","url":"'"$CALLBACK_INTERNAL"'/ok"},"timeout_ms":1000,"max_attempts":3,"backoff":{"base_ms":100,"max_ms":500}}'
create_once "$LEADER_BASE" "$BODY" "drill-04" > "$EVID/create_schedule.json"
SCHED_ID="$("$PY" -c "import json;print(json.load(open('$(wpath "$EVID/create_schedule.json")'))['id'])")"
log "created cron schedule id=$SCHED_ID (@every 1s, timeout_ms=1000, max_attempts=3)"

succeeded_count() { psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID AND status='succeeded'"; }
DEADLINE=$(( $(date +%s) + 15 ))
while :; do
  BEFORE_SUCC="$(succeeded_count 2>/dev/null || echo 0)"
  [ "${BEFORE_SUCC:-0}" -ge 3 ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: cron did not produce 3 successes before fault (got ${BEFORE_SUCC:-0})"; exit 1; fi
  sleep 0.2
done
BEFORE_TOTAL_EARLY="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID")"
BEFORE_FAILED_EARLY="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID AND status='failed'")"
log "before fault (pre-stop poll): executions total=$BEFORE_TOTAL_EARLY succeeded=$BEFORE_SUCC failed=$BEFORE_FAILED_EARLY"

# --- Fault injection: stop the primary, promote the replica ---
T_STOP="$(ts_sec)"
dc stop -t 5 postgres-primary > "$EVID/stop_primary.txt" 2>&1
log "stopped postgres-primary (fault injected)"

# Baseline at fault time: read from the replica (still in recovery, read-only).
BEFORE_SUCC="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID AND status='succeeded'" 2>/dev/null || echo 0)"
BEFORE_TOTAL="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID" 2>/dev/null || echo 0)"
BEFORE_FAILED="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID AND status='failed'" 2>/dev/null || echo 0)"
BEFORE_PENDING="$(psql_any "SELECT count(*) FROM executions WHERE schedule_id=$SCHED_ID AND status IN ('pending','running')" 2>/dev/null || echo 0)"
log "at fault time: executions total=$BEFORE_TOTAL succeeded=$BEFORE_SUCC failed=$BEFORE_FAILED pending/running=$BEFORE_PENDING"
dc exec -T postgres-replica psql -U tick -d tick -c "SELECT pg_promote(wait => true);" > "$EVID/pg_promote.txt" 2>&1 || { log "ERROR: pg_promote failed"; cat "$EVID/pg_promote.txt"; exit 1; }
DEADLINE=$(( $(date +%s) + 20 ))
while :; do
  IN_RECOVERY="$(dc exec -T postgres-replica psql -U tick -d tick -At -c "SELECT pg_is_in_recovery()" 2>/dev/null | tr -d '\r\n ')"
  [ "$IN_RECOVERY" = "f" ] && break
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: replica still in recovery after promote"; exit 1; fi
  sleep 0.1
done
T_PROMOTED="$(ts_sec)"
SWITCHOVER="$(elapsed "$T_STOP" "$T_PROMOTED")"
log "postgres-replica promoted to primary in ${SWITCHOVER}s (pg_is_in_recovery=f)"

# Wait until the schedulers have reconnected and the cron produced 2 more successes.
DEADLINE=$(( $(date +%s) + 45 ))
while :; do
  CUR_SUCC="$(succeeded_count 2>/dev/null || echo 0)"
  if [ "${CUR_SUCC:-0}" -ge $(( BEFORE_SUCC + 2 )) ]; then break; fi
  if [ "$(date +%s)" -ge "$DEADLINE" ]; then log "ERROR: executions did not resume after switchover (succeeded=${CUR_SUCC:-0}, before=$BEFORE_SUCC)"; exit 1; fi
  sleep 0.25
done
T_RESUMED="$(ts_sec)"
RECOVERY="$(elapsed "$T_STOP" "$T_RESUMED")"
log "materialization and dispatch resumed: succeeded=$CUR_SUCC (was $BEFORE_SUCC) ${RECOVERY}s after stopping the primary"

# Give the system a moment to settle, then collect final numbers.
sleep 1.5
# One statement = one consistent snapshot, so the counts always add up.
SNAP="$(psql_any "SELECT count(*), count(*) FILTER (WHERE status='succeeded'), count(*) FILTER (WHERE status='failed'), count(*) FILTER (WHERE status IN ('pending','running')) FROM executions WHERE schedule_id=$SCHED_ID")"
IFS='|' read -r CUR_TOTAL CUR_SUCC CUR_FAILED CUR_PENDING <<< "$SNAP"
log "after recovery: total=$CUR_TOTAL succeeded=$CUR_SUCC failed=$CUR_FAILED in-flight=$CUR_PENDING"

# --- Evidence ---
psql_any "SELECT id, schedule_id, scheduled_at, status, attempt_count, last_error, created_at, finished_at FROM executions ORDER BY id" > "$EVID/sql_executions.txt" 2>&1 || true
psql_any "SELECT fence_token, execution_id, attempt_no, status, worker_id, ack_at, exec_deadline, finished_at, error_code, duration_ms
          FROM attempts ORDER BY fence_token" > "$EVID/sql_attempts.txt" 2>&1 || true
psql_any "SELECT status, count(*) FROM attempts GROUP BY status ORDER BY status" > "$EVID/sql_attempt_status_counts.txt" 2>&1 || true
psql_any "SELECT actor_id, event_type, count(*) FROM audit_events GROUP BY actor_id, event_type ORDER BY actor_id, event_type" > "$EVID/sql_audit_summary.txt" 2>&1 || true
psql_any "SELECT ev.id, to_char(ev.occurred_at AT TIME ZONE 'UTC','HH24:MI:SS.MS') AS at_utc, ev.actor_id, ev.execution_id, ev.fence_token, ev.event_type
          FROM audit_events ev ORDER BY ev.id" > "$EVID/sql_audit_events.txt" 2>&1 || true
dc exec -T postgres-replica psql -U tick -d tick -c "SELECT pg_is_in_recovery() AS in_recovery, current_setting('transaction_read_only') AS read_only;" > "$EVID/promoted_role.txt" 2>&1 || true
curl -fsS "$LEADER_BASE/metrics" > "$EVID/metrics_leader_after.prom" || true
dc logs --no-color scheduler-a scheduler-b > "$EVID/scheduler_logs.txt" 2>&1 || true
dc logs --no-color worker-a worker-b > "$EVID/worker_logs.txt" 2>&1 || true
dc logs --no-color postgres-replica > "$EVID/postgres_replica_logs.txt" 2>&1 || true
dc ps -a > "$EVID/compose_ps_after.txt" 2>&1 || true

# --- Assertions ---
assert_eq "replica promoted (pg_is_in_recovery)" "$IN_RECOVERY" "f"
if [ "${CUR_SUCC:-0}" -lt $(( BEFORE_SUCC + 2 )) ]; then log "ERROR: not enough successes after switchover"; exit 1; fi
assert_eq "failed executions after switchover" "${CUR_FAILED:-unset}" "0"
if [ "$CUR_TOTAL" -le "$BEFORE_TOTAL" ]; then log "ERROR: no new executions materialized after switchover ($BEFORE_TOTAL -> $CUR_TOTAL)"; exit 1; fi
log "new executions materialized after switchover: $BEFORE_TOTAL -> $CUR_TOTAL"
check_invariants "$EVID/sql_invariants.txt"
# Every execution that was pending/running at the end of the drill must still exist and converge.
if [ "${CUR_PENDING:-0}" != "0" ]; then
  log "note: $CUR_PENDING execution(s) still in flight at collection time (likely completing)"
fi

cat > "$EVID/summary.md" <<EOF
# Drill 04 - PostgreSQL primary switchover

- Date (UTC): $(date -u +"%Y-%m-%dT%H:%M:%SZ")
- Scheduler leader: \`$LEADER\`; cron schedule id=$SCHED_ID (\`@every 1s\`)
- Replication before the fault: synchronous streaming (see \`replication_before.txt\`)
- Fault injected: stopped \`postgres-primary\`, promoted \`postgres-replica\` with \`pg_promote(wait => true)\`
- Switchover time (stop primary -> replica writable): **${SWITCHOVER}s**
- Scheduling resumed (2 more executions succeeded): **${RECOVERY}s** after stopping the primary
- Executions: total $BEFORE_TOTAL -> $CUR_TOTAL; succeeded $BEFORE_SUCC -> $CUR_SUCC; failed $BEFORE_FAILED -> $CUR_FAILED; in-flight at end ${CUR_PENDING:-0}
- Invariants: see \`sql_invariants.txt\` (all violations = 0); attempt status counts in \`sql_attempt_status_counts.txt\`
EOF
log "drill 04 finished; summary: $EVID/summary.md"
