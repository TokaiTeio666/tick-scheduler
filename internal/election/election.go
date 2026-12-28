// Package election implements leader election with etcd Session + Campaign.
// Leadership is bound to a term context: as soon as the session lease is
// lost, termCtx is canceled, all leader loops exit, and the instance
// re-campaigns with a fresh session.
package election

import (
	"context"
	"log/slog"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"

	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// TermInfo describes one leadership term.
type TermInfo struct {
	InstanceID string
	Key        string // etcd key of the elected leader
	Rev        int64  // revision at which the leader key was created
}

// Elector runs the campaign loop.
type Elector struct {
	client     *clientv3.Client
	prefix     string
	instanceID string
	ttl        time.Duration
	logger     *slog.Logger
	metrics    *observability.Metrics
}

// New creates an Elector.
func New(client *clientv3.Client, prefix, instanceID string, ttl time.Duration, logger *slog.Logger, m *observability.Metrics) *Elector {
	return &Elector{
		client:     client,
		prefix:     prefix,
		instanceID: instanceID,
		ttl:        ttl,
		logger:     logger,
		metrics:    m,
	}
}

// Run campaigns until ctx is canceled. onLeader is invoked once per term and
// must block until termCtx is done (or the instance is shutting down); when it
// returns, the term is closed, the key is resigned and a new campaign starts.
func (e *Elector) Run(ctx context.Context, onLeader func(termCtx context.Context, term TermInfo)) {
	ttlSec := int(e.ttl.Seconds())
	if ttlSec < 1 {
		ttlSec = 1
	}
	for {
		if ctx.Err() != nil {
			return
		}
		sess, err := concurrency.NewSession(e.client, concurrency.WithTTL(ttlSec), concurrency.WithContext(ctx))
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			e.logger.Warn("etcd session failed; retrying", "err", err)
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}
		el := concurrency.NewElection(sess, e.prefix)
		if err := el.Campaign(ctx, e.instanceID); err != nil {
			_ = sess.Close()
			if ctx.Err() != nil {
				return
			}
			e.logger.Warn("campaign failed; retrying", "err", err)
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}

		term := TermInfo{InstanceID: e.instanceID, Key: el.Key(), Rev: el.Rev()}
		e.metrics.Leader.Set(1)
		e.metrics.TermChanges.WithLabelValues("acquired").Inc()
		e.logger.Info("acquired leadership", "term_key", term.Key, "term_rev", term.Rev)

		termCtx, cancel := context.WithCancel(ctx)
		// Lease loss (session.Done) cancels the term context immediately.
		go func() {
			select {
			case <-sess.Done():
				cancel()
			case <-termCtx.Done():
			}
		}()
		// Losing the leader key itself (another party deleted it or the lease
		// was revoked) also ends the term instead of running on as a zombie
		// leader while a successor is elected.
		keyWatch := e.client.Watch(termCtx, el.Key())
		go func() {
			for {
				select {
				case <-termCtx.Done():
					return
				case resp, ok := <-keyWatch:
					if !ok || resp.Canceled {
						cancel()
						return
					}
					for _, ev := range resp.Events {
						if ev.Type == clientv3.EventTypeDelete || string(ev.Kv.Value) != e.instanceID {
							e.logger.Warn("leader key lost; canceling term", "term_key", el.Key())
							cancel()
							return
						}
					}
				}
			}
		}()

		onLeader(termCtx, term)

		cancel()
		e.metrics.Leader.Set(0)
		e.metrics.TermChanges.WithLabelValues("lost").Inc()

		// Best-effort resign so a healthy shutdown hands over immediately.
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = el.Resign(rctx)
		rcancel()
		_ = sess.Close()

		if ctx.Err() != nil {
			return
		}
		e.logger.Info("leadership term ended; re-campaigning", "term_key", term.Key)
	}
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
