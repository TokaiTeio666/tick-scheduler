// Package registry maintains the in-memory table of healthy workers from
// etcd: an initial Get snapshot at revision R followed by Watch(WithRev(R)).
// start_revision is inclusive, so R's event may replay once; PUT/DELETE are
// idempotent (no gap, no harm). On compaction or broken watch, it resyncs.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// Worker is the value registered under the worker prefix.
type Worker struct {
	ID        string    `json:"id"`
	GRPCAddr  string    `json:"grpc_addr"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Version   string    `json:"version,omitempty"`
}

// Registry keeps a local view of registered workers.
type Registry struct {
	client  *clientv3.Client
	prefix  string
	logger  *slog.Logger
	metrics *observability.Metrics

	mu      sync.RWMutex
	workers map[string]Worker

	// watchFn is swappable in tests to inject broken/compacted watches.
	watchFn func(ctx context.Context, rev int64) clientv3.WatchChan
}

// New creates an empty Registry.
func New(client *clientv3.Client, prefix string, logger *slog.Logger, m *observability.Metrics) *Registry {
	r := &Registry{
		client:  client,
		prefix:  prefix,
		logger:  logger,
		metrics: m,
		workers: map[string]Worker{},
	}
	r.watchFn = func(ctx context.Context, rev int64) clientv3.WatchChan {
		return r.client.Watch(ctx, r.prefix, clientv3.WithPrefix(), clientv3.WithRev(rev))
	}
	return r
}

// Snapshot returns the current workers sorted by ID.
func (r *Registry) Snapshot() []Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Worker, 0, len(r.workers))
	for _, w := range r.workers {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get returns a worker by ID.
func (r *Registry) Get(id string) (Worker, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	w, ok := r.workers[id]
	return w, ok
}

// Count returns the number of registered workers.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.workers)
}

// Run maintains the registry until ctx is canceled. It returns nil on
// graceful cancellation.
func (r *Registry) Run(ctx context.Context) error {
	first := true
	for {
		if ctx.Err() != nil {
			return nil
		}
		resp, err := r.client.Get(ctx, r.prefix, clientv3.WithPrefix())
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			r.logger.Warn("registry snapshot failed", "err", err)
			if !sleepCtx(ctx, 500*time.Millisecond) {
				return nil
			}
			continue
		}
		snapshot := make(map[string]Worker, len(resp.Kvs))
		for _, kv := range resp.Kvs {
			if w, ok := parseWorker(r.prefix, kv.Key, kv.Value); ok {
				snapshot[w.ID] = w
			}
		}
		r.replace(snapshot)
		if !first {
			r.metrics.RegistryResync.Inc()
			r.logger.Info("registry resynced", "revision", resp.Header.Revision, "workers", len(snapshot))
		}
		first = false
		rev := resp.Header.Revision
		r.logger.Info("registry snapshot loaded", "revision", rev, "workers", len(snapshot))

		// Watch from R (WithRev is inclusive): R's event may replay once; PUT/DELETE are idempotent.
		wch := r.watchFn(ctx, rev)
		resync := false
		for !resync {
			select {
			case <-ctx.Done():
				return nil
			case wresp, ok := <-wch:
				if !ok {
					if ctx.Err() != nil {
						return nil
					}
					// Watch got compacted (the client cancels the channel with
					// ErrCompacted) or the stream broke: full resync.
					r.logger.Warn("registry watch closed or compacted; resyncing")
					resync = true
					break
				}
				if wresp.Canceled || wresp.CompactRevision != 0 {
					r.logger.Warn("registry watch canceled; resyncing",
						"compact_revision", wresp.CompactRevision, "err", wresp.Err())
					resync = true
					break
				}
				for _, ev := range wresp.Events {
					switch ev.Type {
					case mvccpb.PUT:
						if w, ok := parseWorker(r.prefix, ev.Kv.Key, ev.Kv.Value); ok {
							r.put(w)
						}
					case mvccpb.DELETE:
						r.del(string(ev.Kv.Key))
					}
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return nil
		}
	}
}

func (r *Registry) replace(workers map[string]Worker) {
	r.mu.Lock()
	r.workers = workers
	n := len(workers)
	r.mu.Unlock()
	r.metrics.RegistryWorkers.Set(float64(n))
}

func (r *Registry) put(w Worker) {
	r.mu.Lock()
	r.workers[w.ID] = w
	n := len(r.workers)
	r.mu.Unlock()
	r.metrics.RegistryWorkers.Set(float64(n))
	r.logger.Info("worker registered", "worker_id", w.ID, "grpc_addr", w.GRPCAddr)
}

func (r *Registry) del(key string) {
	id := strings.TrimPrefix(key, r.prefix)
	r.mu.Lock()
	delete(r.workers, id)
	n := len(r.workers)
	r.mu.Unlock()
	r.metrics.RegistryWorkers.Set(float64(n))
	r.logger.Info("worker removed", "worker_id", id)
}

func parseWorker(prefix string, key, val []byte) (Worker, bool) {
	id := strings.TrimPrefix(string(key), prefix)
	if id == "" {
		return Worker{}, false
	}
	var w Worker
	if err := json.Unmarshal(val, &w); err != nil {
		return Worker{}, false
	}
	w.ID = id
	if w.GRPCAddr == "" {
		return Worker{}, false
	}
	return w, true
}

// ErrNoWorkers is returned by helpers when the registry is empty.
var ErrNoWorkers = errors.New("no workers registered")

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
