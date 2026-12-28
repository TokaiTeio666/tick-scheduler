package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/TokaiTeio666/tick-scheduler/internal/backoff"
	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

// ResultInput is the worker-reported outcome of one attempt.
type ResultInput struct {
	FenceToken   int64
	Success      bool
	HTTPStatus   int32 // 0 when no HTTP response was received
	ErrorCode    string
	ErrorMessage string
	DurationMS   int64
	Now          time.Time
}

// ResultOutcome reports what ApplyResult did.
type ResultOutcome struct {
	Applied         bool // false when the fencing guard rejected a stale result
	AttemptStatus   string
	ExecutionStatus string
	RetryBaseMS     int64
	NextAttemptAt   *time.Time
}

// ApplyResult records a worker result with a fencing guard (fence_token must
// still be the running attempt) and, in the same transaction, decides whether
// the execution succeeds, retries with backoff, or fails terminally. Audit
// events are written for both the attempt and the execution.
func (s *Store) ApplyResult(ctx context.Context, actorID string, in ResultInput) (ResultOutcome, error) {
	var out ResultOutcome
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		attemptStatus := domain.AttemptFailed
		if in.Success {
			attemptStatus = domain.AttemptSucceeded
		}
		var httpArg any
		if in.HTTPStatus > 0 {
			httpArg = in.HTTPStatus
		}
		var codeArg any
		if in.ErrorCode != "" {
			codeArg = in.ErrorCode
		}

		var executionID int64
		var attemptNo int
		var workerID string
		err := tx.QueryRow(ctx, `UPDATE attempts
			SET status = $2, finished_at = $3, http_status = $4, error_code = $5, duration_ms = $6
			WHERE fence_token = $1 AND status = 'running'
			RETURNING execution_id, attempt_no, worker_id`,
			in.FenceToken, attemptStatus, in.Now, httpArg, codeArg, in.DurationMS,
		).Scan(&executionID, &attemptNo, &workerID)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil // stale result: rejected by fencing guard
			}
			return fmt.Errorf("update attempt: %w", err)
		}

		var execStatus string
		var attemptCount, maxAttempts int
		var backoffBase, backoffMax int64
		if err := tx.QueryRow(ctx, `SELECT e.status, e.attempt_count, s.max_attempts, s.backoff_base_ms, s.backoff_max_ms
			FROM executions e JOIN schedules s ON s.id = e.schedule_id
			WHERE e.id = $1 FOR UPDATE OF e`, executionID).
			Scan(&execStatus, &attemptCount, &maxAttempts, &backoffBase, &backoffMax); err != nil {
			return fmt.Errorf("lock execution: %w", err)
		}

		f := in.FenceToken
		attemptDetail := map[string]any{
			"attempt_no": attemptNo, "worker_id": workerID, "http_status": in.HTTPStatus,
			"error_code": in.ErrorCode, "duration_ms": in.DurationMS,
		}
		if in.ErrorMessage != "" {
			attemptDetail["error_message"] = in.ErrorMessage
		}

		if in.Success {
			if _, err := tx.Exec(ctx, `UPDATE executions
				SET status = 'succeeded', finished_at = $2, last_error = NULL WHERE id = $1`,
				executionID, in.Now); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventAttemptSucceeded, attemptDetail); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventExecutionSucceeded, map[string]any{
				"attempt_no": attemptNo,
			}); err != nil {
				return err
			}
			out = ResultOutcome{Applied: true, AttemptStatus: attemptStatus, ExecutionStatus: domain.ExecutionSucceeded}
			return nil
		}

		// Failure: retry or terminate.
		if attemptCount < maxAttempts {
			baseMS := backoff.BaseDelay(backoffBase, backoffMax, attemptCount).Milliseconds()
			var next time.Time
			if err := tx.QueryRow(ctx, `UPDATE executions
				SET status = 'pending', last_error = $2,
				    next_attempt_at = now() + ($3::double precision * (0.5 + random() * 0.5)) * interval '1 millisecond'
				WHERE id = $1
				RETURNING next_attempt_at`, executionID, in.ErrorCode, float64(baseMS)).Scan(&next); err != nil {
				return fmt.Errorf("schedule retry: %w", err)
			}
			if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventAttemptFailed, attemptDetail); err != nil {
				return err
			}
			if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventExecutionRetry, map[string]any{
				"attempt_no": attemptNo, "reason": in.ErrorCode, "base_delay_ms": baseMS, "next_attempt_at": next,
			}); err != nil {
				return err
			}
			out = ResultOutcome{
				Applied: true, AttemptStatus: attemptStatus, ExecutionStatus: domain.ExecutionPending,
				RetryBaseMS: baseMS, NextAttemptAt: &next,
			}
			return nil
		}

		if _, err := tx.Exec(ctx, `UPDATE executions
			SET status = 'failed', finished_at = $2, last_error = $3 WHERE id = $1`,
			executionID, in.Now, in.ErrorCode); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventAttemptFailed, attemptDetail); err != nil {
			return err
		}
		if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventExecutionFailed, map[string]any{
			"attempt_no": attemptNo, "reason": in.ErrorCode,
		}); err != nil {
			return err
		}
		out = ResultOutcome{Applied: true, AttemptStatus: attemptStatus, ExecutionStatus: domain.ExecutionFailed}
		return nil
	})
	if err != nil {
		return ResultOutcome{}, err
	}
	return out, nil
}
