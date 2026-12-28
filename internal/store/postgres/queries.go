package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

const executionCols = `id, schedule_id, scheduled_at, status, attempt_count, next_attempt_at,
	idempotency_key, last_error, created_at, finished_at`

func scanExecution(row rowScanner) (*domain.Execution, error) {
	var e domain.Execution
	err := row.Scan(&e.ID, &e.ScheduleID, &e.ScheduledAt, &e.Status, &e.AttemptCount, &e.NextAttemptAt,
		&e.IdempotencyKey, &e.LastError, &e.CreatedAt, &e.FinishedAt)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

const attemptCols = `fence_token, execution_id, attempt_no, status, worker_id, dispatched_at, ack_deadline,
	ack_at, exec_deadline, finished_at, http_status, error_code, duration_ms`

func scanAttempt(row rowScanner) (domain.Attempt, error) {
	var a domain.Attempt
	err := row.Scan(&a.FenceToken, &a.ExecutionID, &a.AttemptNo, &a.Status, &a.WorkerID, &a.DispatchedAt, &a.AckDeadline,
		&a.AckAt, &a.ExecDeadline, &a.FinishedAt, &a.HTTPStatus, &a.ErrorCode, &a.DurationMS)
	return a, err
}

// GetExecution returns an execution with all of its attempts ordered by
// fence_token (i.e. attempt order).
func (s *Store) GetExecution(ctx context.Context, id int64) (*domain.Execution, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+executionCols+` FROM executions WHERE id = $1`, id)
	e, err := scanExecution(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+attemptCols+` FROM attempts WHERE execution_id = $1 ORDER BY fence_token`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		e.Attempts = append(e.Attempts, a)
	}
	return e, rows.Err()
}

// ListExecutions returns executions, newest first, optionally filtered by
// schedule id and/or status.
func (s *Store) ListExecutions(ctx context.Context, scheduleID int64, status string, limit int) ([]domain.Execution, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var conds []string
	var args []any
	if scheduleID > 0 {
		args = append(args, scheduleID)
		conds = append(conds, fmt.Sprintf("schedule_id = $%d", len(args)))
	}
	if status != "" {
		args = append(args, status)
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	q := `SELECT ` + executionCols + ` FROM executions`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Execution
	for rows.Next() {
		e, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// ListAudit returns audit events of an execution in chronological order.
func (s *Store) ListAudit(ctx context.Context, executionID int64, limit int) ([]domain.AuditEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.pool.Query(ctx, `SELECT id, occurred_at, actor_id, execution_id, fence_token, event_type, detail
		FROM audit_events WHERE execution_id = $1 ORDER BY id ASC LIMIT $2`, executionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AuditEvent
	for rows.Next() {
		var ev domain.AuditEvent
		var detail []byte
		if err := rows.Scan(&ev.ID, &ev.OccurredAt, &ev.ActorID, &ev.ExecutionID, &ev.FenceToken, &ev.EventType, &detail); err != nil {
			return nil, err
		}
		if len(detail) > 0 {
			ev.Detail = json.RawMessage(detail)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// Stats returns backlog gauges: due schedules and pending executions.
func (s *Store) Stats(ctx context.Context) (dueSchedules, pendingExecutions int64, err error) {
	err = s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM schedules WHERE status = 'active' AND next_run_at <= now()),
		(SELECT count(*) FROM executions WHERE status = 'pending')`).Scan(&dueSchedules, &pendingExecutions)
	return
}

// CountActiveAttemptsPerExecution returns execution ids that currently have
// more than one active attempt (must always be empty; used by drills/tests).
func (s *Store) CountActiveAttemptsPerExecution(ctx context.Context) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT execution_id FROM attempts
		WHERE status IN ('pending_ack', 'running') GROUP BY execution_id HAVING count(*) > 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
