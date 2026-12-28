# Drill 03 - etcd Raft leader failure

- Date (UTC): 2026-12-28T07:46:09Z
- Scheduler leader: `scheduler-b`
- Fault injected: `docker compose kill etcd1` (the Raft leader of the 3-node etcd cluster); container exit code 137
- New Raft leader: `etcd0`, term 2 -> 3, elected in **2.096s**
- Control plane healthy again (1 scheduler leader + 2 registered workers) after 2.719s
- Scheduler leadership term changed by the failover: yes (0 -> 1 acquisitions across both schedulers)
- Pre-fault schedule execution: succeeded; post-fault schedule execution: succeeded
- Invariants: see `sql_invariants.txt` (all violations = 0)
