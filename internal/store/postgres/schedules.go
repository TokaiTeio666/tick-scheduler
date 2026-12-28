package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

const scheduleCols = `id, name, kind, timezone, cron_expr, run_at, next_run_at, status,
	callback_method, callback_url, callback_headers, callback_body,
	timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms,
	idempotency_key, created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSchedule(row rowScanner) (*domain.Schedule, error) {
	var s domain.Schedule
	var headers, body []byte
	err := row.Scan(
		&s.ID, &s.Name, &s.Kind, &s.Timezone, &s.CronExpr, &s.RunAt, &s.NextRunAt, &s.Status,
		&s.CallbackMethod, &s.CallbackURL, &headers, &body,
		&s.TimeoutMS, &s.MaxAttempts, &s.BackoffBaseMS, &s.BackoffMaxMS,
		&s.IdempotencyKey, &s.CreatedAt, &s.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	s.CallbackHeaders = map[string]string{}
	if len(headers) > 0 {
		if err := json.Unmarshal(headers, &s.CallbackHeaders); err != nil {
			return nil, fmt.Errorf("decode callback_headers: %w", err)
		}
	}
	if len(body) > 0 {
		s.CallbackBody = json.RawMessage(body)
	}
	return &s, nil
}

// CreateScheduleInput describes a new schedule. NextRunAt is the first fire
// time computed by the caller from the schedule spec.
type CreateScheduleInput struct {
	Name            string
	Kind            string
	Timezone        string
	CronExpr        string
	RunAt           *time.Time
	NextRunAt       time.Time
	CallbackMethod  string
	CallbackURL     string
	CallbackHeaders map[string]string
	CallbackBody    json.RawMessage
	TimeoutMS       int
	MaxAttempts     int
	BackoffBaseMS   int64
	BackoffMaxMS    int64
	IdempotencyKey  string
}

// CreateSchedule inserts a schedule. When IdempotencyKey is set and already
// exists, the existing schedule is returned with replayed=true and nothing is
// inserted.
func (s *Store) CreateSchedule(ctx context.Context, in CreateScheduleInput) (sched *domain.Schedule, replayed bool, err error) {
	headers := in.CallbackHeaders
	if headers == nil {
		headers = map[string]string{}
	}
	headersJSON, err := json.Marshal(headers)
	if err != nil {
		return nil, false, err
	}
	var bodyArg any
	if len(in.CallbackBody) > 0 {
		bodyArg = []byte(in.CallbackBody)
	}
	var cronArg, runAtArg, keyArg any
	if in.Kind == domain.KindCron {
		cronArg = in.CronExpr
	} else {
		runAtArg = in.RunAt
	}
	if in.IdempotencyKey != "" {
		keyArg = in.IdempotencyKey
	}

	const q = `INSERT INTO schedules
		(name, kind, timezone, cron_expr, run_at, next_run_at, status,
		 callback_method, callback_url, callback_headers, callback_body,
		 timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6, 'active', $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING ` + scheduleCols

	row := s.pool.QueryRow(ctx, q,
		in.Name, in.Kind, in.Timezone, cronArg, runAtArg, in.NextRunAt,
		in.CallbackMethod, in.CallbackURL, headersJSON, bodyArg,
		in.TimeoutMS, in.MaxAttempts, in.BackoffBaseMS, in.BackoffMaxMS, keyArg,
	)
	sched, err = scanSchedule(row)
	if err == nil {
		return sched, false, nil
	}
	if errors.Is(err, pgx.ErrNoRows) && in.IdempotencyKey != "" {
		existing, err2 := s.GetScheduleByIdempotencyKey(ctx, in.IdempotencyKey)
		if err2 != nil {
			return nil, false, err2
		}
		return existing, true, nil
	}
	return nil, false, err
}

// GetSchedule returns a schedule by id.
func (s *Store) GetSchedule(ctx context.Context, id int64) (*domain.Schedule, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE id = $1`, id)
	sched, err := scanSchedule(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sched, err
}

// GetScheduleByIdempotencyKey returns the schedule stored for a given key.
func (s *Store) GetScheduleByIdempotencyKey(ctx context.Context, key string) (*domain.Schedule, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+scheduleCols+` FROM schedules WHERE idempotency_key = $1`, key)
	sched, err := scanSchedule(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return sched, err
}

// PauseSchedule moves an active schedule to paused.
func (s *Store) PauseSchedule(ctx context.Context, id int64) (*domain.Schedule, error) {
	row := s.pool.QueryRow(ctx, `UPDATE schedules SET status = 'paused', updated_at = now()
		WHERE id = $1 AND status = 'active' RETURNING `+scheduleCols, id)
	sched, err := scanSchedule(row)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.GetSchedule(ctx, id); gerr != nil {
			return nil, gerr
		}
		return nil, ErrConflict
	}
	return sched, err
}

// CancelSchedule moves an active or paused schedule to canceled.
func (s *Store) CancelSchedule(ctx context.Context, id int64) (*domain.Schedule, error) {
	row := s.pool.QueryRow(ctx, `UPDATE schedules SET status = 'canceled', updated_at = now()
		WHERE id = $1 AND status IN ('active', 'paused') RETURNING `+scheduleCols, id)
	sched, err := scanSchedule(row)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := s.GetSchedule(ctx, id); gerr != nil {
			return nil, gerr
		}
		return nil, ErrConflict
	}
	return sched, err
}
