# Drill 01 - Scheduler leader failover

- Date (UTC): 2026-12-28T07:44:51Z
- Initial leader: `scheduler-a` (container `tick-drills-scheduler-a-1`)
- Fault injected: deleted etcd election key `/tick-scheduler/election/7b3fa2bb9b464f09`
- Takeover time by `scheduler-b`: **1.060s** (resume baseline 1.21s)
- Old leader loops after term loss: loop_running=0, leader=0
- Execution: id=1, final status=succeeded, attempts=2
- Attempt 1: fence_token=1, worker=worker-a, status=exec_timeout, reclaimed 24.070s after ACK / 70ms after the 24s exec_deadline (resume baseline 24.3s)
- Attempt 2: fence_token=2 (> 1), worker=worker-a, status=succeeded
- Audit actor_id: ACK by `scheduler-a`, reclaim by `scheduler-b`, success by `scheduler-b`
- Invariants: see `sql_invariants.txt` (all violations = 0)
