# Drill 02 - Worker kill (SIGKILL)

- Date (UTC): 2026-12-28T07:45:31Z
- Leader: `scheduler-a`
- Fault injected: `docker compose kill worker-a` (SIGKILL) while its callback was in flight; container exit code 137
- Worker etcd key expired **6.546s** after kill (5s lease); leader registry dropped to 1 worker after 7.076s
- Execution: id=1, final status=succeeded, attempts=2
- Attempt 1: fence_token=1, worker=worker-a, status=exec_timeout (reclaimed at exec_deadline)
- Attempt 2: fence_token=2 (> 1), worker=worker-b (survivor), status=succeeded
- Invariants: see `sql_invariants.txt` (all violations = 0)
