//go:build integration

package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/TokaiTeio666/tick-scheduler/internal/election"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// TestElectionFailoverCancelsTerm: two electors campaign against real etcd.
// Deleting the leader key must cancel the old term context and hand
// leadership to the other instance quickly.
func TestElectionFailoverCancelsTerm(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := discardLogger()

	type ev struct {
		id   string
		kind string
		term election.TermInfo
		at   time.Time
	}
	events := make(chan ev, 32)

	mkOnLeader := func(id string) func(context.Context, election.TermInfo) {
		return func(termCtx context.Context, term election.TermInfo) {
			events <- ev{id, "acquired", term, time.Now()}
			<-termCtx.Done()
			events <- ev{id, "canceled", term, time.Now()}
		}
	}

	m1 := observability.NewMetrics(prometheus.NewRegistry())
	m2 := observability.NewMetrics(prometheus.NewRegistry())
	el1 := election.New(e.client, e.prefix+"election", "inst-1", 2*time.Second, logger, m1)
	el2 := election.New(e.client, e.prefix+"election", "inst-2", 2*time.Second, logger, m2)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); el1.Run(ctx, mkOnLeader("inst-1")) }()
	go func() { defer wg.Done(); el2.Run(ctx, mkOnLeader("inst-2")) }()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	var first ev
	select {
	case first = <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("no leader elected within 5s")
	}
	if first.kind != "acquired" {
		t.Fatalf("first event = %+v", first)
	}
	if first.term.Key == "" {
		t.Fatal("leader key is empty")
	}
	leaderID := first.id
	otherID := "inst-2"
	if leaderID == "inst-2" {
		otherID = "inst-1"
	}

	// Simulate leader failure: the leader key is deleted (like a killed pod
	// whose lease is revoked).
	delAt := time.Now()
	if _, err := e.client.Delete(ctx, first.term.Key); err != nil {
		t.Fatalf("delete leader key: %v", err)
	}

	// Expect: old leader's term canceled, other instance acquires.
	var gotCanceled, gotAcquired bool
	var takeover time.Duration
	timeout := time.After(6 * time.Second)
	for !(gotCanceled && gotAcquired) {
		select {
		case ev := <-events:
			switch ev.kind {
			case "canceled":
				if ev.id == leaderID && ev.term.Key == first.term.Key {
					gotCanceled = true
				}
			case "acquired":
				if ev.id == otherID {
					gotAcquired = true
					takeover = ev.at.Sub(delAt)
				}
			}
		case <-timeout:
			t.Fatalf("failover incomplete: canceled=%v acquired=%v", gotCanceled, gotAcquired)
		}
	}
	t.Logf("takeover after leader key deletion: %s", takeover)
	if takeover > 3*time.Second {
		t.Errorf("takeover took %s, want < 3s", takeover)
	}

	// The old leader key must be gone and the election prefix must still hold
	// candidate keys (both instances are campaigning again).
	old, err := e.client.Get(ctx, first.term.Key)
	if err != nil || len(old.Kvs) != 0 {
		t.Errorf("old leader key still present: kvs=%d err=%v", len(old.Kvs), err)
	}
	keys, err := e.client.Get(ctx, e.prefix+"election", clientv3.WithPrefix())
	if err != nil || len(keys.Kvs) == 0 {
		t.Errorf("election prefix empty after failover: kvs=%d err=%v", len(keys.Kvs), err)
	}

	// The new leader (the other instance) has its Leader gauge set to 1.
	otherMetrics := m1
	if otherID == "inst-2" {
		otherMetrics = m2
	}
	waitUntil(t, 3*time.Second, 20*time.Millisecond, "new leader gauge == 1", func() bool {
		return testutil.ToFloat64(otherMetrics.Leader) == 1
	})

	// Cancel everything: both electors return.
	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("electors did not exit after cancel")
	}
}
