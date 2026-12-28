# Drill 04 - PostgreSQL primary switchover

- Date (UTC): 2026-12-28T07:47:05Z
- Scheduler leader: `scheduler-a`; cron schedule id=1 (`@every 1s`)
- Replication before the fault: synchronous streaming (see `replication_before.txt`)
- Fault injected: stopped `postgres-primary`, promoted `postgres-replica` with `pg_promote(wait => true)`
- Switchover time (stop primary -> replica writable): **8.313s**
- Scheduling resumed (2 more executions succeeded): **10.131s** after stopping the primary
- Executions: total 6 -> 12; succeeded 6 -> 12; failed 0 -> 0; in-flight at end 0
- Invariants: see `sql_invariants.txt` (all violations = 0); attempt status counts in `sql_attempt_status_counts.txt`
