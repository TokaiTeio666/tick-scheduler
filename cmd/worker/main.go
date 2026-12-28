// Command worker is the tick-scheduler data plane: it registers itself in
// etcd with a 5s lease, serves the gRPC Execute stream and performs HTTP
// callbacks with the schedule's execution timeout.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/TokaiTeio666/tick-scheduler/internal/config"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/worker"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadWorker()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})).
		With("service", "worker", "instance_id", cfg.InstanceID, "version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", observability.Handler(reg))
	metricsMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	metricsSrv := &http.Server{Addr: cfg.MetricsAddr, Handler: metricsMux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		logger.Info("metrics server listening", "addr", cfg.MetricsAddr)
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics server failed", "err", err)
			stop()
		}
	}()

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen grpc %s: %w", cfg.GRPCAddr, err)
	}

	httpClient := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 0, // the per-callback context deadline is authoritative
	}}
	exec := worker.NewExecutor(httpClient, logger)
	grpcServer := worker.NewGRPCServer(worker.NewServer(exec, logger, metrics))

	registrar, err := worker.NewRegistrar(etcdClient, cfg.WorkerKeyPrefix, worker.Registration{
		ID:        cfg.InstanceID,
		GRPCAddr:  cfg.AdvertiseAddr,
		StartedAt: time.Now().UTC(),
		Version:   version,
	}, cfg.WorkerLeaseTTL, logger, metrics)
	if err != nil {
		return err
	}

	go registrar.Run(ctx)
	go func() {
		if err := grpcServer.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("grpc server failed", "err", err)
			stop()
		}
	}()
	logger.Info("worker starting",
		"grpc_addr", cfg.GRPCAddr, "advertise_addr", cfg.AdvertiseAddr,
		"lease_ttl", cfg.WorkerLeaseTTL.String(), "worker_key_prefix", cfg.WorkerKeyPrefix)

	<-ctx.Done()
	logger.Info("shutdown requested: draining worker")
	stopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		logger.Warn("graceful stop timed out; forcing stop")
		grpcServer.Stop()
	}
	shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = metricsSrv.Shutdown(shCtx)
	logger.Info("worker stopped")
	return nil
}
