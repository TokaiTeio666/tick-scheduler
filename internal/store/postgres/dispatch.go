package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

// WorkerPicker chooses a worker for an execution. ok=false aborts the batch
// with ErrNoWorker so executions are never claimed without a destination.
type WorkerPicker func(executionID int64) (workerID string, ok bool)

// ClaimedAttempt is everything the dispatcher needs to push an attempt to a
// worker over gRPC.
type ClaimedAttempt struct {
	FenceToken      int64
	ExecutionID     int64
	ScheduleID      int64
	AttemptNo       int
	WorkerID        string
	DispatchedAt    time.Time
	AckDeadline     time.Time
	TimeoutMS       int
	CallbackMethod  string
	CallbackURL     string
	CallbackHeaders map[string]string
	CallbackBody    []byte
}

// ClaimForDispatch atomically claims pending executions that are due, moves
// them to running (attempt_count+1) and creates one pending_ack attempt per
// execution with a fresh (monotonic) fence_token. The partial unique index
// attempts_one_active_uq is the last line of defence against double dispatch.
func (s *Store) ClaimForDispatch(ctx context.Context, limit int, ackTimeout time.Duration, actorID string, pick WorkerPicker) ([]ClaimedAttempt, error) {
	if limit <= 0 {
		return nil, nil
	}
	var out []ClaimedAttempt
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH claimed AS (
				SELECT e.id
				FROM executions e
				WHERE e.status = 'pending' AND e.next_attempt_at <= now()
				ORDER BY e.next_attempt_at, e.id
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			UPDATE executions e
			   SET status = 'running', attempt_count = e.attempt_count + 1
			  FROM claimed c, schedules s
			 WHERE e.id = c.id AND s.id = e.schedule_id
			RETURNING e.id, e.schedule_id, e.attempt_count,
			          s.timeout_ms, s.callback_method, s.callback_url, s.callback_headers, s.callback_body`, limit)
		if err != nil {
			return fmt.Errorf("claim pending executions: %w", err)
		}
		type row struct {
			execID      int64
			scheduleID  int64
			attemptNo   int
			timeoutMS   int
			method, url string
			headers     []byte
			body        []byte
		}
		var claimed []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.execID, &r.scheduleID, &r.attemptNo, &r.timeoutMS, &r.method, &r.url, &r.headers, &r.body); err != nil {
				rows.Close()
				return fmt.Errorf("scan claimed execution: %w", err)
			}
			claimed = append(claimed, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(claimed) == 0 {
			return nil
		}

		// Pick workers before inserting attempts: if the registry drained,
		// abort so nothing is claimed without a destination.
		workerIDs := make([]string, len(claimed))
		for i, c := range claimed {
			id, ok := pick(c.execID)
			if !ok {
				return ErrNoWorker
			}
			workerIDs[i] = id
		}

		dispatchedAt := time.Now()
		ackDeadline := dispatchedAt.Add(ackTimeout)
		out = make([]ClaimedAttempt, 0, len(claimed))
		for i, c := range claimed {
			var fence int64
			if err := tx.QueryRow(ctx, `INSERT INTO attempts
				(execution_id, attempt_no, status, worker_id, dispatched_at, ack_deadline)
				VALUES ($1, $2, 'pending_ack', $3, $4, $5)
				RETURNING fence_token`,
				c.execID, c.attemptNo, workerIDs[i], dispatchedAt, ackDeadline).Scan(&fence); err != nil {
				return fmt.Errorf("insert attempt for execution %d: %w", c.execID, err)
			}
			f := fence
			if err := insertAudit(ctx, tx, actorID, c.execID, &f, domain.EventAttemptDispatched, map[string]any{
				"attempt_no": c.attemptNo, "worker_id": workerIDs[i], "ack_deadline": ackDeadline,
			}); err != nil {
				return fmt.Errorf("audit dispatch: %w", err)
			}
			headers := map[string]string{}
			if len(c.headers) > 0 {
				if err := json.Unmarshal(c.headers, &headers); err != nil {
					return fmt.Errorf("decode callback_headers: %w", err)
				}
			}
			out = append(out, ClaimedAttempt{
				FenceToken:      fence,
				ExecutionID:     c.execID,
				ScheduleID:      c.scheduleID,
				AttemptNo:       c.attemptNo,
				WorkerID:        workerIDs[i],
				DispatchedAt:    dispatchedAt,
				AckDeadline:     ackDeadline,
				TimeoutMS:       c.timeoutMS,
				CallbackMethod:  c.method,
				CallbackURL:     c.url,
				CallbackHeaders: headers,
				CallbackBody:    c.body,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MarkAcked moves a pending_ack attempt to running with the ACK timestamp and
// the execution deadline derived from the schedule timeout. It returns false
// when the fencing guard does not match (attempt already reclaimed or stale).
func (s *Store) MarkAcked(ctx context.Context, fenceToken int64, ackAt time.Time, timeout time.Duration, actorID string) (bool, error) {
	applied := false
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var executionID int64
		var attemptNo int
		err := tx.QueryRow(ctx, `UPDATE attempts
			SET status = 'running', ack_at = $2, exec_deadline = $3
			WHERE fence_token = $1 AND status = 'pending_ack'
			RETURNING execution_id, attempt_no`,
			fenceToken, ackAt, ackAt.Add(timeout)).Scan(&executionID, &attemptNo)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil
			}
			return err
		}
		f := fenceToken
		if err := insertAudit(ctx, tx, actorID, executionID, &f, domain.EventAttemptAcked, map[string]any{
			"attempt_no": attemptNo, "ack_at": ackAt, "exec_deadline": ackAt.Add(timeout),
		}); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}
