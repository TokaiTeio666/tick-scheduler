// Command scheduler is the tick-scheduler control plane: HTTP API, etcd
// leader election and the four leader loops (materialize / reclaim / dispatch
// / registry-watch) bound to the leadership term.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/TokaiTeio666/tick-scheduler/internal/api"
	"github.com/TokaiTeio666/tick-scheduler/internal/config"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/scheduler"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "scheduler:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadScheduler()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).
		With("service", "scheduler", "instance_id", cfg.InstanceID, "version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("postgres config: %w", err)
	}
	defer pool.Close()
	if err := waitPing(ctx, pool, 30*time.Second); err != nil {
		return fmt.Errorf("postgres not reachable: %w", err)
	}

	etcdClient, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.EtcdEndpoints,
		DialTimeout: 5 * time.Second,
		Logger:      zap.NewNop(),
	})
	if err != nil {
		return fmt.Errorf("etcd client: %w", err)
	}
	defer func() { _ = etcdClient.Close() }()

	reg := observability.NewRegistry()
	metrics := observability.NewMetrics(reg)
	store := postgres.New(pool)

	sched := scheduler.New(cfg, store, etcdClient, logger, metrics)
	apiSrv := api.New(store, logger, observability.Handler(reg))
	httpSrv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		sched.Run(ctx)
	}()
	go func() {
		logger.Info("api server listening", "addr", cfg.APIAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("api server failed", "err", err)
			stop()
		}
	}()
	logger.Info("scheduler starting",
		"election_prefix", cfg.ElectionPrefix, "election_ttl", cfg.ElectionTTL.String(),
		"materializers", cfg.MaterializerConcurrency, "materializer_batch", cfg.MaterializerBatch,
		"ack_timeout", cfg.AckTimeout.String(), "recovery_interval", cfg.RecoveryInterval.String())

	<-ctx.Done()
	logger.Info("shutdown requested: stopping API and waiting for leadership loops to exit")
	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shCtx)
	select {
	case <-schedDone:
		logger.Info("scheduler stopped cleanly")
	case <-time.After(15 * time.Second):
		logger.Warn("timed out waiting for scheduler loops to exit")
	}
	return nil
}

func waitPing(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := pool.Ping(pctx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
