-- Invariant checks executed after every fault drill.
-- Every row must report violations = 0.
SELECT 'active_attempts_per_execution' AS check_name, count(*) AS violations
FROM (
    SELECT execution_id
    FROM attempts
    WHERE status IN ('pending_ack', 'running')
    GROUP BY execution_id
    HAVING count(*) > 1
) d
UNION ALL
SELECT 'duplicate_materialization', count(*)
FROM (
    SELECT 1
    FROM executions
    GROUP BY schedule_id, scheduled_at
    HAVING count(*) > 1
) d
UNION ALL
SELECT 'execution_running_without_active_attempt', count(*)
FROM executions e
WHERE e.status = 'running'
  AND NOT EXISTS (
      SELECT 1 FROM attempts a
      WHERE a.execution_id = e.id AND a.status IN ('pending_ack', 'running')
  )
UNION ALL
SELECT 'terminal_attempt_missing_audit', count(*)
FROM attempts a
WHERE a.status IN ('succeeded', 'failed', 'ack_timeout', 'exec_timeout')
  AND NOT EXISTS (
      SELECT 1 FROM audit_events ev
      WHERE ev.fence_token = a.fence_token
        AND ev.event_type IN ('attempt.succeeded', 'attempt.failed', 'attempt.ack_timeout', 'attempt.exec_timeout')
  );
