package worker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"

	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// Registration is the JSON value stored under the worker's etcd key.
type Registration struct {
	ID        string    `json:"id"`
	GRPCAddr  string    `json:"grpc_addr"`
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version,omitempty"`
}

// Registrar keeps the worker registered in etcd with a short lease (default
// 5s). When the lease is lost it re-registers automatically.
type Registrar struct {
	client  *clientv3.Client
	prefix  string
	id      string
	ttl     time.Duration
	value   []byte
	logger  *slog.Logger
	metrics *observability.Metrics
}

// NewRegistrar creates a Registrar.
func NewRegistrar(client *clientv3.Client, prefix string, reg Registration, ttl time.Duration, logger *slog.Logger, m *observability.Metrics) (*Registrar, error) {
	value, err := json.Marshal(reg)
	if err != nil {
		return nil, err
	}
	return &Registrar{
		client:  client,
		prefix:  prefix,
		id:      reg.ID,
		ttl:     ttl,
		value:   value,
		logger:  logger,
		metrics: m,
	}, nil
}

// Run blocks until ctx is canceled.
func (r *Registrar) Run(ctx context.Context) {
	defer r.metrics.WorkerRegistered.Set(0)
	for {
		if ctx.Err() != nil {
			return
		}
		err := r.registerOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			r.metrics.WorkerLeaseFailures.Inc()
			r.logger.Warn("worker registration lost; re-registering", "err", err)
		}
		t := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (r *Registrar) registerOnce(ctx context.Context) error {
	ttlSec := int(r.ttl.Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	sess, err := concurrency.NewSession(r.client, concurrency.WithTTL(ttlSec), concurrency.WithContext(ctx))
	if err != nil {
		return err
	}
	defer func() { _ = sess.Close() }()

	putCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	key := r.prefix + r.id
	if _, err := r.client.Put(putCtx, key, string(r.value), clientv3.WithLease(sess.Lease())); err != nil {
		return err
	}
	r.metrics.WorkerRegistered.Set(1)
	r.logger.Info("worker registered", "key", key, "lease_ttl", r.ttl.String())

	select {
	case <-ctx.Done():
		r.metrics.WorkerRegistered.Set(0)
		return nil
	case <-sess.Done():
		r.metrics.WorkerRegistered.Set(0)
		return errors.New("etcd lease lost")
	}
}
