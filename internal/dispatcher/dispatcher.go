// Package dispatcher claims pending executions, pushes attempts to workers
// over gRPC and applies ACK/result events with fencing guards.
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	tickv1 "github.com/TokaiTeio666/tick-scheduler/gen/tick/v1"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/registry"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

// Dispatcher is the dispatch loop of the leader.
type Dispatcher struct {
	store       *postgres.Store
	reg         *registry.Registry
	actorID     string
	ackTimeout  time.Duration
	batch       int
	concurrency int
	interval    time.Duration
	logger      *slog.Logger
	metrics     *observability.Metrics

	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

// New creates a Dispatcher.
func New(store *postgres.Store, reg *registry.Registry, actorID string, ackTimeout time.Duration, batch, concurrency int, interval time.Duration, logger *slog.Logger, m *observability.Metrics) *Dispatcher {
	return &Dispatcher{
		store:       store,
		reg:         reg,
		actorID:     actorID,
		ackTimeout:  ackTimeout,
		batch:       batch,
		concurrency: concurrency,
		interval:    interval,
		logger:      logger,
		metrics:     m,
		conns:       map[string]*grpc.ClientConn{},
	}
}

// PickWorker builds a deterministic picker: rendezvous hashing of
// execution id over the healthy workers in the snapshot.
func PickWorker(workers []registry.Worker) postgres.WorkerPicker {
	return func(executionID int64) (string, bool) {
		if len(workers) == 0 {
			return "", false
		}
		bestIdx := 0
		var best uint64
		for i, w := range workers {
			h := fnv.New64a()
			_, _ = fmt.Fprintf(h, "%d:%s", executionID, w.ID)
			// mix64 finalizer: FNV alone is poorly distributed on short keys.
			x := h.Sum64()
			x ^= x >> 30
			x *= 0xbf58476d1ce4e5b9
			x ^= x >> 27
			x *= 0x94d049bb133111eb
			x ^= x >> 31
			if i == 0 || x > best {
				best = x
				bestIdx = i
			}
		}
		return workers[bestIdx].ID, true
	}
}

// Run blocks until ctx is canceled and all in-flight attempts have returned.
func (d *Dispatcher) Run(ctx context.Context) {
	d.metrics.LoopRunning.WithLabelValues("dispatcher").Set(1)
	defer d.metrics.LoopRunning.WithLabelValues("dispatcher").Set(0)

	sem := make(chan struct{}, d.concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		workers := d.reg.Snapshot()
		if len(workers) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		addrByID := make(map[string]string, len(workers))
		for _, w := range workers {
			addrByID[w.ID] = w.GRPCAddr
		}

		start := time.Now()
		items, err := d.store.ClaimForDispatch(ctx, d.batch, d.ackTimeout, d.actorID, PickWorker(workers))
		d.metrics.DBTxSeconds.WithLabelValues("dispatch").Observe(time.Since(start).Seconds())
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, postgres.ErrNoWorker) {
				d.metrics.DispatchAttempts.WithLabelValues("no_worker").Inc()
			} else {
				d.metrics.DispatchAttempts.WithLabelValues("error").Inc()
				d.logger.Warn("claim for dispatch failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		if len(items) == 0 {
			if _, pending, serr := d.store.Stats(ctx); serr == nil {
				d.metrics.PendingExecutions.Set(float64(pending))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			}
		}
		d.metrics.DispatchAttempts.WithLabelValues("ok").Add(float64(len(items)))
		for _, it := range items {
			it := it
			addr := addrByID[it.WorkerID]
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				d.handleAttempt(ctx, it, addr)
			}()
		}
		// Loop immediately: a full batch means there is likely more work.
	}
}

func (d *Dispatcher) connFor(addr string) (*grpc.ClientConn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.conns[addr]; ok {
		return c, nil
	}
	c, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	d.conns[addr] = c
	return c, nil
}

func (d *Dispatcher) handleAttempt(ctx context.Context, it postgres.ClaimedAttempt, addr string) {
	log := d.logger.With("execution_id", it.ExecutionID, "fence_token", it.FenceToken, "worker_id", it.WorkerID, "attempt_no", it.AttemptNo)
	if addr == "" {
		log.Warn("worker address unknown; leaving attempt for ack-timeout recovery")
		return
	}
	conn, err := d.connFor(addr)
	if err != nil {
		log.Warn("grpc client failed; leaving attempt for ack-timeout recovery", "err", err)
		return
	}
	timeout := time.Duration(it.TimeoutMS) * time.Millisecond
	// Client-side upper bound only prevents goroutine leaks; the database
	// deadlines (ack_deadline / exec_deadline) are authoritative.
	callCtx, cancel := context.WithTimeout(ctx, d.ackTimeout+timeout+5*time.Second)
	defer cancel()

	stream, err := tickv1.NewWorkerServiceClient(conn).Execute(callCtx, &tickv1.ExecuteRequest{
		FenceToken:  it.FenceToken,
		ExecutionId: it.ExecutionID,
		Callback: &tickv1.HttpCallback{
			Method:  it.CallbackMethod,
			Url:     it.CallbackURL,
			Headers: it.CallbackHeaders,
			Body:    it.CallbackBody,
		},
		TimeoutMs: int64(it.TimeoutMS),
	})
	if err != nil {
		log.Warn("execute rpc failed; relying on ack-timeout recovery", "err", err)
		return
	}

	ev, err := stream.Recv()
	if err != nil || ev.GetAck() == nil {
		log.Warn("ack not received; relying on ack-timeout recovery", "err", err)
		return
	}

	ackAt := time.Now()
	applied, err := d.store.MarkAcked(ctx, it.FenceToken, ackAt, timeout, d.actorID)
	if err != nil {
		log.Warn("mark acked failed; relying on ack-timeout recovery", "err", err)
		return
	}
	if !applied {
		d.metrics.StaleResults.Inc()
		log.Info("ack fenced out: attempt already reclaimed")
		return
	}

	for {
		ev, err := stream.Recv()
		if err != nil {
			log.Warn("stream closed before result; relying on exec-timeout recovery", "err", err)
			return
		}
		r := ev.GetResult()
		if r == nil {
			continue
		}
		start := time.Now()
		outcome, err := d.store.ApplyResult(ctx, d.actorID, postgres.ResultInput{
			FenceToken:   it.FenceToken,
			Success:      r.Success,
			HTTPStatus:   r.HttpStatus,
			ErrorCode:    r.ErrorCode,
			ErrorMessage: r.ErrorMessage,
			DurationMS:   r.DurationMs,
			Now:          time.Now(),
		})
		d.metrics.DBTxSeconds.WithLabelValues("result").Observe(time.Since(start).Seconds())
		if err != nil {
			log.Warn("apply result failed; relying on exec-timeout recovery", "err", err)
			return
		}
		if !outcome.Applied {
			d.metrics.StaleResults.Inc()
			log.Info("stale result rejected by fencing guard")
			return
		}
		d.recordOutcome(log, it, outcome, r.DurationMs)
		return
	}
}

func (d *Dispatcher) recordOutcome(log *slog.Logger, it postgres.ClaimedAttempt, outcome postgres.ResultOutcome, durationMS int64) {
	label := "failed"
	if outcome.AttemptStatus == "succeeded" {
		label = "succeeded"
	}
	d.metrics.AttemptDurationSeconds.WithLabelValues(label).Observe(float64(durationMS) / 1000.0)
	switch outcome.ExecutionStatus {
	case "succeeded":
		d.metrics.ExecutionsTerminal.WithLabelValues("succeeded").Inc()
		log.Info("execution succeeded", "duration_ms", durationMS)
	case "pending":
		d.metrics.RetriesScheduled.Inc()
		log.Info("attempt failed; retry scheduled", "next_attempt_at", outcome.NextAttemptAt, "base_delay_ms", outcome.RetryBaseMS)
	default:
		d.metrics.ExecutionsTerminal.WithLabelValues("failed").Inc()
		log.Info("execution failed terminally", "duration_ms", durationMS)
	}
}
