package postgres

import (
	"context"
	"fmt"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

// ReclaimResult summarizes one reclaim transaction.
type ReclaimResult struct {
	AckTimeouts  int
	ExecTimeouts int
	Retried      int
	Failed       int
}

// ReclaimExpired closes every expired attempt (pending_ack past ack_deadline
// or running past exec_deadline) in ONE CTE statement: it classifies the
// timeout, closes the attempt, decides retry vs terminal failure for the
// execution, computes backoff in SQL and writes audit events for both the
// attempt and the execution - all in a single transaction.
func (s *Store) ReclaimExpired(ctx context.Context, actorID string, batch int) (ReclaimResult, error) {
	var res ReclaimResult
	const q = `
WITH expired AS (
    SELECT a.fence_token, a.execution_id,
           CASE WHEN a.status = 'pending_ack' THEN 'ack_timeout' ELSE 'exec_timeout' END AS timeout_kind
    FROM attempts a
    WHERE (a.status = 'pending_ack' AND a.ack_deadline <= now())
       OR (a.status = 'running'     AND a.exec_deadline <= now())
    ORDER BY a.fence_token
    LIMIT $1
    FOR UPDATE SKIP LOCKED
),
closed_attempts AS (
    UPDATE attempts a
       SET status      = e.timeout_kind,
           finished_at = now(),
           error_code  = e.timeout_kind,
           duration_ms = CASE WHEN e.timeout_kind = 'exec_timeout'
                              THEN GREATEST(0, (extract(epoch FROM now() - a.ack_at) * 1000)::bigint) END
      FROM expired e
     WHERE a.fence_token = e.fence_token
    RETURNING a.fence_token, a.execution_id, e.timeout_kind
),
decided AS (
    UPDATE executions x
       SET status = CASE WHEN x.attempt_count >= s.max_attempts THEN 'failed' ELSE 'pending' END,
           next_attempt_at = CASE WHEN x.attempt_count >= s.max_attempts THEN NULL
                                  ELSE now() + make_interval(secs => (
                                       LEAST(s.backoff_max_ms, s.backoff_base_ms * power(2::double precision, (x.attempt_count - 1)::double precision))
                                       / 1000.0) * (0.5 + random() * 0.5)) END,
           finished_at = CASE WHEN x.attempt_count >= s.max_attempts THEN now() END,
           last_error = c.timeout_kind
      FROM closed_attempts c
      JOIN executions ex ON ex.id = c.execution_id
      JOIN schedules  s  ON s.id  = ex.schedule_id
     WHERE x.id = c.execution_id
       AND x.status = 'running'
    RETURNING x.id AS execution_id, x.status, x.next_attempt_at, x.attempt_count, c.fence_token, c.timeout_kind,
              LEAST(s.backoff_max_ms, s.backoff_base_ms * power(2::double precision, (x.attempt_count - 1)::double precision))::bigint AS base_delay_ms
),
audited AS (
    INSERT INTO audit_events (actor_id, execution_id, fence_token, event_type, detail)
    SELECT $2, d.execution_id, d.fence_token, ev.event_type, ev.detail
    FROM decided d
    CROSS JOIN LATERAL (VALUES
        (1, 'attempt.' || d.timeout_kind,
            jsonb_build_object('timeout_kind', d.timeout_kind, 'attempt_no', d.attempt_count)),
        (2, CASE WHEN d.status = 'failed' THEN 'execution.failed' ELSE 'execution.retry_scheduled' END,
            jsonb_build_object('reason', d.timeout_kind, 'attempt_no', d.attempt_count,
                               'next_attempt_at', d.next_attempt_at, 'execution_status', d.status,
                               'backoff_base_ms', d.base_delay_ms))
    ) AS ev(ord, event_type, detail)
    RETURNING 1
)
SELECT execution_id, status, timeout_kind FROM decided`

	rows, err := s.pool.Query(ctx, q, batch, actorID)
	if err != nil {
		return res, fmt.Errorf("reclaim expired: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var executionID int64
		var status, kind string
		if err := rows.Scan(&executionID, &status, &kind); err != nil {
			return res, err
		}
		switch kind {
		case domain.ErrCodeAckTimeout:
			res.AckTimeouts++
		case domain.ErrCodeExecTimeout:
			res.ExecTimeouts++
		}
		if status == domain.ExecutionFailed {
			res.Failed++
		} else {
			res.Retried++
		}
	}
	return res, rows.Err()
}
