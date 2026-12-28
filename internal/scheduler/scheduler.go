// Package scheduler wires leader election with the four leader loops:
// materializer, reclaimer, dispatcher and the worker-registry watch loop.
package scheduler

import (
	"context"
	"log/slog"
	"sync"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/TokaiTeio666/tick-scheduler/internal/config"
	"github.com/TokaiTeio666/tick-scheduler/internal/dispatcher"
	"github.com/TokaiTeio666/tick-scheduler/internal/election"
	"github.com/TokaiTeio666/tick-scheduler/internal/materializer"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/reclaimer"
	"github.com/TokaiTeio666/tick-scheduler/internal/registry"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

// Scheduler is the composition root of all leader-side components.
type Scheduler struct {
	cfg     config.Scheduler
	logger  *slog.Logger
	metrics *observability.Metrics
	elector *election.Elector
	mat     *materializer.Materializer
	rec     *reclaimer.Reclaimer
	disp    *dispatcher.Dispatcher
	reg     *registry.Registry
}

// New wires all components.
func New(cfg config.Scheduler, store *postgres.Store, etcd *clientv3.Client, logger *slog.Logger, m *observability.Metrics) *Scheduler {
	reg := registry.New(etcd, cfg.WorkerKeyPrefix, logger, m)
	return &Scheduler{
		cfg:     cfg,
		logger:  logger,
		metrics: m,
		elector: election.New(etcd, cfg.ElectionPrefix, cfg.InstanceID, cfg.ElectionTTL, logger, m),
		mat:     materializer.New(store, cfg.MaterializerConcurrency, cfg.MaterializerBatch, cfg.MaterializerInterval, logger, m),
		rec:     reclaimer.New(store, cfg.InstanceID, cfg.RecoveryInterval, cfg.RecoveryBatch, logger, m),
		disp:    dispatcher.New(store, reg, cfg.InstanceID, cfg.AckTimeout, cfg.DispatchBatch, cfg.DispatchConcurrency, cfg.DispatchInterval, logger, m),
		reg:     reg,
	}
}

// Registry exposes the worker registry (tests use it).
func (s *Scheduler) Registry() *registry.Registry { return s.reg }

// Run campaigns for leadership until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) {
	s.elector.Run(ctx, s.runTerm)
}

// runTerm runs the four loops under the term context. When the lease is lost
// (termCtx canceled) all loops are told to stop and runTerm only returns once
// every one of them has exited, so the instance can never keep dispatching
// with a stale term.
func (s *Scheduler) runTerm(termCtx context.Context, term election.TermInfo) {
	log := s.logger.With("term_key", term.Key, "term_rev", term.Rev)
	log.Info("term started: launching materializer/reclaimer/dispatcher/registry-watch")

	var wg sync.WaitGroup
	start := func(name string, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(termCtx)
			log.Info("loop exited", "loop", name)
		}()
	}
	start("materializer", s.mat.Run)
	start("reclaimer", s.rec.Run)
	start("dispatcher", s.disp.Run)
	start("registry-watch", func(ctx context.Context) { _ = s.reg.Run(ctx) })

	<-termCtx.Done()
	log.Info("term context canceled: waiting for materializer/reclaimer/dispatcher/registry-watch to exit")
	wg.Wait()
	log.Info("all four loops exited")
}
