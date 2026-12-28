// Package materializer turns due schedules into executions.
package materializer

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/schedule"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

// Materializer runs N concurrent materialization workers.
type Materializer struct {
	store       *postgres.Store
	concurrency int
	batch       int
	interval    time.Duration
	logger      *slog.Logger
	metrics     *observability.Metrics
}

// New creates a Materializer.
func New(store *postgres.Store, concurrency, batch int, interval time.Duration, logger *slog.Logger, m *observability.Metrics) *Materializer {
	return &Materializer{
		store:       store,
		concurrency: concurrency,
		batch:       batch,
		interval:    interval,
		logger:      logger,
		metrics:     m,
	}
}

// Plan computes the next_run_at / status and the scheduled_at to materialize.
//   - once: scheduled_at = run_at, schedule becomes completed
//   - cron: scheduled_at = the claimed next_run_at, next_run_at = next(now) in
//     the schedule's IANA time zone (misfire policy: skip missed occurrences)
func Plan(sc domain.Schedule, now time.Time) (postgres.MaterializeDecision, error) {
	switch sc.Kind {
	case domain.KindOnce:
		if sc.RunAt == nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("once schedule %d has no run_at", sc.ID)
		}
		return postgres.MaterializeDecision{
			ScheduledAt: *sc.RunAt,
			NextRunAt:   nil,
			NewStatus:   domain.ScheduleCompleted,
		}, nil
	case domain.KindCron:
		if sc.CronExpr == nil || sc.NextRunAt == nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("cron schedule %d missing cron_expr/next_run_at", sc.ID)
		}
		next, err := schedule.NextCron(*sc.CronExpr, sc.Timezone, now)
		if err != nil {
			return postgres.MaterializeDecision{}, fmt.Errorf("schedule %d: %w", sc.ID, err)
		}
		return postgres.MaterializeDecision{
			ScheduledAt: *sc.NextRunAt,
			NextRunAt:   &next,
			NewStatus:   domain.ScheduleActive,
		}, nil
	default:
		return postgres.MaterializeDecision{}, fmt.Errorf("schedule %d has unknown kind %q", sc.ID, sc.Kind)
	}
}

// Run starts the workers and blocks until ctx is canceled and every worker
// has exited.
func (m *Materializer) Run(ctx context.Context) {
	m.metrics.LoopRunning.WithLabelValues("materializer").Set(1)
	defer m.metrics.LoopRunning.WithLabelValues("materializer").Set(0)

	var wg sync.WaitGroup
	for i := 0; i < m.concurrency; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			m.worker(ctx, id)
		}(i)
	}
	wg.Wait()
}

func (m *Materializer) worker(ctx context.Context, id int) {
	lastStats := time.Time{}
	for {
		if ctx.Err() != nil {
			return
		}
		res, err := m.MaterializeOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.logger.Warn("materialize batch failed", "worker", id, "err", err)
			if !sleepCtx(ctx, m.interval) {
				return
			}
			continue
		}
		// Refresh backlog gauges at most twice per second.
		if res.Claimed > 0 && time.Since(lastStats) > 500*time.Millisecond {
			lastStats = time.Now()
			if due, pending, err := m.store.Stats(ctx); err == nil {
				m.metrics.DueSchedules.Set(float64(due))
				m.metrics.PendingExecutions.Set(float64(pending))
			}
		}
		if res.Claimed >= m.batch {
			continue // batch was full: immediately claim the next one
		}
		if !sleepCtx(ctx, m.interval) {
			return
		}
	}
}

// MaterializeOnce claims and materializes a single batch.
func (m *Materializer) MaterializeOnce(ctx context.Context) (postgres.MaterializeResult, error) {
	start := time.Now()
	res, err := m.store.MaterializeBatch(ctx, m.batch, start, Plan)
	m.metrics.DBTxSeconds.WithLabelValues("materialize").Observe(time.Since(start).Seconds())
	if err != nil {
		return res, err
	}
	if res.Claimed > 0 {
		m.metrics.MaterializeBatchSeconds.Observe(time.Since(start).Seconds())
		for _, d := range res.ItemDurations {
			m.metrics.MaterializeItemSeconds.Observe(d.Seconds())
		}
	}
	if res.Created > 0 {
		m.metrics.ExecutionsCreated.Add(float64(res.Created))
	}
	if res.Duplicates > 0 {
		m.metrics.MaterializeDuplicates.Add(float64(res.Duplicates))
	}
	return res, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
