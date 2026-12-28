// Package reclaimer periodically drives the single-statement reclaim CTE.
package reclaimer

import (
	"context"
	"log/slog"
	"time"

	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

// Reclaimer runs the recovery loop.
type Reclaimer struct {
	store    *postgres.Store
	actorID  string
	interval time.Duration
	batch    int
	logger   *slog.Logger
	metrics  *observability.Metrics
}

// New creates a Reclaimer.
func New(store *postgres.Store, actorID string, interval time.Duration, batch int, logger *slog.Logger, m *observability.Metrics) *Reclaimer {
	return &Reclaimer{
		store:    store,
		actorID:  actorID,
		interval: interval,
		batch:    batch,
		logger:   logger,
		metrics:  m,
	}
}

// Run blocks until ctx is canceled.
func (r *Reclaimer) Run(ctx context.Context) {
	r.metrics.LoopRunning.WithLabelValues("reclaimer").Set(1)
	defer r.metrics.LoopRunning.WithLabelValues("reclaimer").Set(0)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.ReclaimOnce(ctx); err != nil && ctx.Err() == nil {
				r.logger.Warn("reclaim failed", "err", err)
			}
		}
	}
}

// ReclaimOnce runs one reclaim batch (one CTE statement, one transaction).
func (r *Reclaimer) ReclaimOnce(ctx context.Context) (postgres.ReclaimResult, error) {
	start := time.Now()
	res, err := r.store.ReclaimExpired(ctx, r.actorID, r.batch)
	r.metrics.DBTxSeconds.WithLabelValues("reclaim").Observe(time.Since(start).Seconds())
	if err != nil {
		return res, err
	}
	if res.AckTimeouts > 0 {
		r.metrics.Reclaims.WithLabelValues("ack_timeout").Add(float64(res.AckTimeouts))
	}
	if res.ExecTimeouts > 0 {
		r.metrics.Reclaims.WithLabelValues("exec_timeout").Add(float64(res.ExecTimeouts))
	}
	if res.Retried > 0 {
		r.metrics.RetriesScheduled.Add(float64(res.Retried))
	}
	if res.Failed > 0 {
		r.metrics.ExecutionsTerminal.WithLabelValues("failed").Add(float64(res.Failed))
	}
	if res.AckTimeouts+res.ExecTimeouts > 0 {
		r.logger.Info("reclaimed expired attempts",
			"ack_timeouts", res.AckTimeouts, "exec_timeouts", res.ExecTimeouts,
			"retried", res.Retried, "failed", res.Failed, "actor_id", r.actorID)
	}
	return res, nil
}
