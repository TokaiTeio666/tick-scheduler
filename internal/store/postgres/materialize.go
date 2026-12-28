package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

// MaterializeDecision is the outcome of planning one due schedule.
type MaterializeDecision struct {
	// ScheduledAt is the planned fire time written to executions.scheduled_at.
	ScheduledAt time.Time
	// NextRunAt is the next fire time (nil when the schedule completes).
	NextRunAt *time.Time
	// NewStatus is the schedule status after this materialization.
	NewStatus string
}

// PlanFunc computes the materialization decision for a due schedule.
type PlanFunc func(sc domain.Schedule, now time.Time) (MaterializeDecision, error)

// MaterializeResult summarizes one materialization batch.
type MaterializeResult struct {
	Claimed       int
	Created       int
	Duplicates    int
	ItemDurations []time.Duration
}

// MaterializeBatch claims due schedules with FOR UPDATE SKIP LOCKED, advances
// them and inserts executions in one transaction. The UNIQUE (schedule_id,
// scheduled_at) constraint plus ON CONFLICT DO NOTHING guarantees duplicate
// materialization is impossible even if batches overlap or are retried.
func (s *Store) MaterializeBatch(ctx context.Context, limit int, now time.Time, plan PlanFunc) (MaterializeResult, error) {
	var res MaterializeResult
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+scheduleCols+`
			FROM schedules
			WHERE status = 'active' AND next_run_at <= $1
			ORDER BY next_run_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, now, limit)
		if err != nil {
			return fmt.Errorf("claim due schedules: %w", err)
		}
		var due []domain.Schedule
		for rows.Next() {
			sc, err := scanSchedule(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("scan due schedule: %w", err)
			}
			due = append(due, *sc)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		res.Claimed = len(due)
		res.ItemDurations = make([]time.Duration, 0, len(due))
		for _, sc := range due {
			itemStart := time.Now()
			dec, err := plan(sc, now)
			if err != nil {
				return fmt.Errorf("plan schedule %d: %w", sc.ID, err)
			}
			if _, err := tx.Exec(ctx, `UPDATE schedules
				SET next_run_at = $2, status = $3, updated_at = now()
				WHERE id = $1`, sc.ID, dec.NextRunAt, dec.NewStatus); err != nil {
				return fmt.Errorf("advance schedule %d: %w", sc.ID, err)
			}
			// Idempotency-Key semantics: the key makes schedule creation
			// idempotent and, for Once tasks, identifies the single
			// execution (replays never create a second one). Cron schedules
			// fire many times, so their executions must NOT inherit the key -
			// otherwise executions_idem_key_uq would swallow every firing
			// after the first.
			var keyArg any
			if sc.Kind == domain.KindOnce && sc.IdempotencyKey != nil {
				keyArg = *sc.IdempotencyKey
			}
			tag, err := tx.Exec(ctx, `INSERT INTO executions
				(schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
				VALUES ($1, $2, 'pending', $3, $4)
				ON CONFLICT DO NOTHING`, sc.ID, dec.ScheduledAt, now, keyArg)
			if err != nil {
				return fmt.Errorf("insert execution for schedule %d: %w", sc.ID, err)
			}
			if tag.RowsAffected() == 1 {
				res.Created++
			} else {
				res.Duplicates++
			}
			res.ItemDurations = append(res.ItemDurations, time.Since(itemStart))
		}
		return nil
	})
	if err != nil {
		return MaterializeResult{}, err
	}
	return res, nil
}
