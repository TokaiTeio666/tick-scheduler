// Package observability defines all Prometheus metrics exported by the
// scheduler and worker processes. Metric names are referenced by Grafana
// dashboards and Prometheus rules (validated in CI).
package observability

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewRegistry returns a registry with the standard Go/process collectors.
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return reg
}

// Handler returns the /metrics HTTP handler for a registry.
func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}

var (
	fineBuckets     = []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	callbackBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}
)

// Metrics holds every custom metric of tick-scheduler.
type Metrics struct {
	// Scheduler
	Leader                  prometheus.Gauge
	TermChanges             *prometheus.CounterVec
	LoopRunning             *prometheus.GaugeVec
	MaterializeBatchSeconds prometheus.Histogram
	MaterializeItemSeconds  prometheus.Histogram
	ExecutionsCreated       prometheus.Counter
	MaterializeDuplicates   prometheus.Counter
	DueSchedules            prometheus.Gauge
	PendingExecutions       prometheus.Gauge
	DispatchAttempts        *prometheus.CounterVec
	Reclaims                *prometheus.CounterVec
	RetriesScheduled        prometheus.Counter
	ExecutionsTerminal      *prometheus.CounterVec
	StaleResults            prometheus.Counter
	AttemptDurationSeconds  *prometheus.HistogramVec
	RegistryWorkers         prometheus.Gauge
	RegistryResync          prometheus.Counter
	DBTxSeconds             *prometheus.HistogramVec

	// Worker
	WorkerRegistered      prometheus.Gauge
	WorkerLeaseFailures   prometheus.Counter
	WorkerInflight        prometheus.Gauge
	WorkerCallbackSeconds *prometheus.HistogramVec
	WorkerCallbackTotal   *prometheus.CounterVec
}

// NewMetrics registers all metrics against reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	f := promauto.With(reg)
	return &Metrics{
		Leader: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_scheduler_leader", Help: "1 if this scheduler instance currently holds leadership.",
		}),
		TermChanges: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tick_scheduler_term_changes_total", Help: "Leadership term changes.",
		}, []string{"reason"}),
		LoopRunning: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tick_scheduler_loop_running", Help: "1 if the leader loop is running in the current term.",
		}, []string{"loop"}),
		MaterializeBatchSeconds: f.NewHistogram(prometheus.HistogramOpts{
			Name: "tick_scheduler_materialize_batch_seconds", Help: "Duration of one materialization batch.", Buckets: fineBuckets,
		}),
		MaterializeItemSeconds: f.NewHistogram(prometheus.HistogramOpts{
			Name: "tick_scheduler_materialize_item_seconds", Help: "Materialization latency of a single schedule.", Buckets: fineBuckets,
		}),
		ExecutionsCreated: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_scheduler_executions_created_total", Help: "Executions inserted by the materializer.",
		}),
		MaterializeDuplicates: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_scheduler_materialize_duplicates_total", Help: "Materializations dropped by unique constraints (expected 0).",
		}),
		DueSchedules: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_scheduler_due_schedules", Help: "Active schedules whose next_run_at is in the past.",
		}),
		PendingExecutions: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_scheduler_pending_executions", Help: "Executions waiting to be dispatched.",
		}),
		DispatchAttempts: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tick_scheduler_dispatch_attempts_total", Help: "Dispatch attempts by result.",
		}, []string{"result"}),
		Reclaims: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tick_scheduler_reclaims_total", Help: "Attempts reclaimed by the reclaimer.",
		}, []string{"reason"}),
		RetriesScheduled: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_scheduler_retries_scheduled_total", Help: "Executions moved back to pending for retry.",
		}),
		ExecutionsTerminal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tick_scheduler_executions_terminal_total", Help: "Executions reaching a terminal status.",
		}, []string{"status"}),
		StaleResults: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_scheduler_stale_results_total", Help: "Results rejected by the fencing guard.",
		}),
		AttemptDurationSeconds: f.NewHistogramVec(prometheus.HistogramOpts{
			Name: "tick_scheduler_attempt_duration_seconds", Help: "HTTP callback duration reported by the worker (Result.DurationMs).", Buckets: callbackBuckets,
		}, []string{"outcome"}),
		RegistryWorkers: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_scheduler_registry_workers", Help: "Workers currently present in the registry.",
		}),
		RegistryResync: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_scheduler_registry_resync_total", Help: "Full registry resyncs after watch errors or compaction.",
		}),
		DBTxSeconds: f.NewHistogramVec(prometheus.HistogramOpts{
			Name: "tick_scheduler_db_tx_seconds", Help: "Database transaction duration by operation.", Buckets: fineBuckets,
		}, []string{"op"}),

		WorkerRegistered: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_worker_registered", Help: "1 if the worker currently holds a live etcd lease registration.",
		}),
		WorkerLeaseFailures: f.NewCounter(prometheus.CounterOpts{
			Name: "tick_worker_lease_keepalive_failures_total", Help: "Failed worker registrations or lost leases.",
		}),
		WorkerInflight: f.NewGauge(prometheus.GaugeOpts{
			Name: "tick_worker_inflight", Help: "HTTP callbacks currently executing.",
		}),
		WorkerCallbackSeconds: f.NewHistogramVec(prometheus.HistogramOpts{
			Name: "tick_worker_callback_seconds", Help: "HTTP callback duration.", Buckets: callbackBuckets,
		}, []string{"outcome"}),
		WorkerCallbackTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "tick_worker_callback_total", Help: "HTTP callbacks by outcome.",
		}, []string{"outcome"}),
	}
}
