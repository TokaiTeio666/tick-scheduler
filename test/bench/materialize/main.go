// Command bench-materialize measures the materialization baseline: N due
// schedules materialized by M concurrent materializers. It prints (and
// optionally writes) a JSON report with throughput, P99 per-item latency,
// execution count, duplicate count and the Idempotency-Key replay check.
//
//	go run ./test/bench/materialize -schedules 50000 -materializers 4 -batch 200 -out hack/bench/results/latest.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/TokaiTeio666/tick-scheduler/internal/materializer"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/store"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

type Report struct {
	Timestamp                     string  `json:"timestamp"`
	Schedules                     int     `json:"schedules"`
	Materializers                 int     `json:"materializers"`
	BatchSize                     int     `json:"batch_size"`
	ElapsedSeconds                float64 `json:"elapsed_seconds"`
	ThroughputPerSec              float64 `json:"throughput_per_sec"`
	P99ItemMaterializeMS          float64 `json:"p99_item_materialize_ms"`
	ExecutionsCount               int64   `json:"executions_count"`
	DuplicateGroups               int64   `json:"duplicate_groups"`
	DuplicatesMetric              float64 `json:"duplicates_metric"`
	CreatedMetric                 float64 `json:"created_metric"`
	IdempotencyReplayExecutions   int64   `json:"idempotency_replay_executions"`
	IdempotencyReplayReturnedSame bool    `json:"idempotency_replay_returned_same_schedule"`
}

func main() {
	dsn := flag.String("dsn", firstNonEmpty(os.Getenv("TICK_TEST_PG_DSN"), os.Getenv("TICK_DATABASE_URL")), "PostgreSQL DSN")
	n := flag.Int("schedules", 50000, "number of due schedules to seed")
	workers := flag.Int("materializers", 4, "number of concurrent materializers")
	batch := flag.Int("batch", 200, "materializer batch size")
	timeout := flag.Duration("timeout", 5*time.Minute, "overall timeout")
	out := flag.String("out", "", "optional path to write the JSON report")
	flag.Parse()

	if err := run(*dsn, *n, *workers, *batch, *timeout, *out); err != nil {
		fmt.Fprintln(os.Stderr, "bench-materialize:", err)
		os.Exit(1)
	}
}

func run(dsn string, n, workers, batch int, timeout time.Duration, out string) error {
	if dsn == "" {
		return fmt.Errorf("-dsn or TICK_TEST_PG_DSN/TICK_DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	if err := store.Migrate(ctx, pool, nil); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE audit_events, attempts, executions, schedules RESTART IDENTITY CASCADE`); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}

	// Seed N due schedules: even rows are due Once tasks, odd rows are overdue Cron tasks.
	seedStart := time.Now()
	if _, err := pool.Exec(ctx, `
		INSERT INTO schedules (name, kind, timezone, cron_expr, run_at, next_run_at, status,
		                       callback_method, callback_url, timeout_ms, max_attempts, backoff_base_ms, backoff_max_ms)
		SELECT 'bench-' || g,
		       CASE WHEN g % 2 = 0 THEN 'once' ELSE 'cron' END,
		       'UTC',
		       CASE WHEN g % 2 = 1 THEN '* * * * *' END,
		       CASE WHEN g % 2 = 0 THEN now() - interval '1 second' - (g || ' milliseconds')::interval END,
		       now() - interval '1 second' - (g || ' milliseconds')::interval,
		       'active', 'POST', 'http://127.0.0.1:9/bench', 5000, 1, 100, 1000
		FROM generate_series(1, $1::int) g`, n); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	fmt.Printf("seeded %d due schedules in %s\n", n, time.Since(seedStart).Round(time.Millisecond))

	reg := observability.NewRegistry()
	metrics := observability.NewMetrics(reg)
	pgStore := postgres.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mat := materializer.New(pgStore, workers, batch, 200*time.Millisecond, logger, metrics)

	runCtx, stopRun := context.WithCancel(ctx)
	done := make(chan struct{})
	start := time.Now()
	go func() { mat.Run(runCtx); close(done) }()

	var count int64
	for {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM executions`).Scan(&count); err != nil {
			stopRun()
			<-done
			return err
		}
		if count >= int64(n) {
			break
		}
		if ctx.Err() != nil {
			stopRun()
			<-done
			return fmt.Errorf("timed out with %d/%d executions", count, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(start)
	stopRun()
	<-done

	rep := Report{
		Timestamp:            time.Now().UTC().Format(time.RFC3339),
		Schedules:            n,
		Materializers:        workers,
		BatchSize:            batch,
		ElapsedSeconds:       elapsed.Seconds(),
		ThroughputPerSec:     float64(n) / elapsed.Seconds(),
		P99ItemMaterializeMS: histogramQuantileMS(reg, "tick_scheduler_materialize_item_seconds", 0.99),
		ExecutionsCount:      count,
		DuplicatesMetric:     metricValue(reg, "tick_scheduler_materialize_duplicates_total"),
		CreatedMetric:        metricValue(reg, "tick_scheduler_executions_created_total"),
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT 1 FROM executions GROUP BY schedule_id, scheduled_at HAVING count(*) > 1) d`).Scan(&rep.DuplicateGroups); err != nil {
		return err
	}

	// Idempotency-Key replay: creating with the same key twice returns the
	// original schedule and produces exactly one execution.
	runAt := time.Now().Add(-time.Second)
	in := postgres.CreateScheduleInput{
		Name: "bench-idem", Kind: "once", Timezone: "UTC", RunAt: &runAt, NextRunAt: runAt,
		CallbackMethod: "POST", CallbackURL: "http://127.0.0.1:9/bench",
		TimeoutMS: 5000, MaxAttempts: 1, BackoffBaseMS: 100, BackoffMaxMS: 1000,
		IdempotencyKey: "bench-idem-key",
	}
	s1, replayed1, err := pgStore.CreateSchedule(ctx, in)
	if err != nil || replayed1 {
		return fmt.Errorf("idempotency first create: replayed=%v err=%v", replayed1, err)
	}
	s2, replayed2, err := pgStore.CreateSchedule(ctx, in)
	if err != nil || !replayed2 {
		return fmt.Errorf("idempotency replay: replayed=%v err=%v", replayed2, err)
	}
	rep.IdempotencyReplayReturnedSame = s1.ID == s2.ID
	for i := 0; i < 2; i++ {
		if _, err := pgStore.MaterializeBatch(ctx, 10, time.Now(), materializer.Plan); err != nil {
			return fmt.Errorf("idempotency materialize: %w", err)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM executions WHERE idempotency_key = 'bench-idem-key'`).Scan(&rep.IdempotencyReplayExecutions); err != nil {
		return err
	}

	b, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
	if out != "" {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Println("report written to", out)
	}
	if rep.ExecutionsCount != int64(n) || rep.DuplicateGroups != 0 || rep.DuplicatesMetric != 0 ||
		!rep.IdempotencyReplayReturnedSame || rep.IdempotencyReplayExecutions != 1 {
		return fmt.Errorf("baseline assertions failed: %+v", rep)
	}
	return nil
}

func metricValue(reg *prometheus.Registry, name string) float64 {
	mfs, err := reg.Gather()
	if err != nil {
		return 0
	}
	for _, mf := range mfs {
		if mf.GetName() != name || len(mf.Metric) == 0 {
			continue
		}
		switch {
		case mf.Metric[0].Counter != nil:
			return mf.Metric[0].Counter.GetValue()
		case mf.Metric[0].Gauge != nil:
			return mf.Metric[0].Gauge.GetValue()
		}
	}
	return 0
}

// histogramQuantileMS estimates a quantile from a classic Prometheus
// histogram using linear interpolation within the target bucket.
func histogramQuantileMS(reg *prometheus.Registry, name string, q float64) float64 {
	mfs, err := reg.Gather()
	if err != nil {
		return 0
	}
	for _, mf := range mfs {
		if mf.GetName() != name || len(mf.Metric) == 0 || mf.Metric[0].Histogram == nil {
			continue
		}
		h := mf.Metric[0].Histogram
		total := float64(h.GetSampleCount())
		if total == 0 {
			return 0
		}
		rank := q * total
		prevCum, prevUB := 0.0, 0.0
		for _, b := range h.GetBucket() {
			cum := float64(b.GetCumulativeCount())
			if cum >= rank {
				ub := b.GetUpperBound()
				if cum == prevCum {
					return ub * 1000
				}
				frac := (rank - prevCum) / (cum - prevCum)
				return (prevUB + frac*(ub-prevUB)) * 1000
			}
			prevCum, prevUB = cum, b.GetUpperBound()
		}
		return prevUB * 1000
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
