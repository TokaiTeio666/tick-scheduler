//go:build integration

package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	etcdpb "go.etcd.io/etcd/api/v3/etcdserverpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
)

// TestRegistrySnapshotWatchAndCompactionResync uses a real etcd: snapshot +
// Watch(WithRev(R)) picks up registrations and lease deletions, and a compacted /
// canceled watch triggers a full resync after which the registry keeps
// working.
func TestRegistrySnapshotWatchAndCompactionResync(t *testing.T) {
	endpoint := os.Getenv("TICK_TEST_ETCD_ENDPOINT")
	if endpoint == "" {
		t.Skip("TICK_TEST_ETCD_ENDPOINT not set; skipping integration test")
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second, Logger: zap.NewNop()})
	if err != nil {
		t.Fatalf("etcd: %v", err)
	}
	prefix := fmt.Sprintf("/tick-test/registry/%d/", time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		c, cc := context.WithTimeout(context.Background(), 3*time.Second)
		defer cc()
		_, _ = cli.Delete(c, prefix, clientv3.WithPrefix())
		_ = cli.Close()
	})

	m := observability.NewMetrics(prometheus.NewRegistry())
	reg := New(cli, prefix, slog.New(slog.NewTextHandler(io.Discard, nil)), m)

	// Inject a compacted watch on the very first Watch call; later calls use
	// the real etcd watch. This is the exact WatchResponse etcd sends when a
	// watch falls behind the compaction revision.
	orig := reg.watchFn
	var injected atomic.Bool
	reg.watchFn = func(ctx context.Context, rev int64) clientv3.WatchChan {
		if injected.CompareAndSwap(false, true) {
			ch := make(chan clientv3.WatchResponse, 1)
			ch <- clientv3.WatchResponse{
				Canceled:        true,
				CompactRevision: rev - 1,
				Header:          &etcdpb.ResponseHeader{Revision: rev - 1},
			}
			close(ch)
			return ch
		}
		return orig(ctx, rev)
	}

	done := make(chan error, 1)
	go func() { done <- reg.Run(ctx) }()

	// The injected compaction must cause a resync, and the registry must keep
	// running afterwards.
	deadline := time.Now().Add(5 * time.Second)
	for testutil.ToFloat64(m.RegistryResync) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("registry did not resync after compacted watch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !injected.Load() {
		t.Fatal("fake compacted watch was never used")
	}

	put := func(id, addr string) {
		t.Helper()
		b, _ := json.Marshal(Worker{ID: id, GRPCAddr: addr, StartedAt: time.Now().UTC()})
		if _, err := cli.Put(ctx, prefix+id, string(b)); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
	}
	waitCount := func(want int, desc string) []Worker {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			snap := reg.Snapshot()
			if len(snap) == want {
				return snap
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s: have %v", desc, snap)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	put("w1", "127.0.0.1:9001")
	waitCount(1, "worker w1 to appear via watch")
	put("w2", "127.0.0.1:9002")
	snap := waitCount(2, "worker w2 to appear via watch")
	if snap[0].ID != "w1" || snap[1].ID != "w2" {
		t.Fatalf("snapshot not sorted by id: %v", snap)
	}

	// An update of an existing key replaces the value.
	put("w2", "127.0.0.1:9999")
	deadline = time.Now().Add(5 * time.Second)
	for {
		w, _ := reg.Get("w2")
		if w.GRPCAddr == "127.0.0.1:9999" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("w2 update not observed: %+v", w)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Deleting the key removes the worker (this is what happens when a
	// worker's 5s lease expires).
	if _, err := cli.Delete(ctx, prefix+"w1"); err != nil {
		t.Fatal(err)
	}
	snap = waitCount(1, "w1 removal via watch")
	if snap[0].ID != "w2" {
		t.Fatalf("after delete snapshot = %v, want only w2", snap)
	}

	// Malformed / address-less values are ignored.
	_, _ = cli.Put(ctx, prefix+"bad-json", "{not json")
	_, _ = cli.Put(ctx, prefix+"no-addr", `{"id":"no-addr"}`)
	time.Sleep(150 * time.Millisecond)
	if got := reg.Count(); got != 1 {
		t.Fatalf("registry count = %d after malformed puts, want 1", got)
	}
	if got := testutil.ToFloat64(m.RegistryWorkers); got != 1 {
		t.Errorf("registry_workers gauge = %v, want 1", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("registry Run returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("registry Run did not return after cancel")
	}
}

// TestRegistryResyncPicksUpAnExistingWorker verifies that the snapshot part
// of the loop loads workers that were registered before the registry started.
func TestRegistryPicksUpPreExistingWorkers(t *testing.T) {
	endpoint := os.Getenv("TICK_TEST_ETCD_ENDPOINT")
	if endpoint == "" {
		t.Skip("TICK_TEST_ETCD_ENDPOINT not set; skipping integration test")
	}
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 5 * time.Second, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("/tick-test/registry-pre/%d/", time.Now().UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		c, cc := context.WithTimeout(context.Background(), 3*time.Second)
		defer cc()
		_, _ = cli.Delete(c, prefix, clientv3.WithPrefix())
		_ = cli.Close()
	})
	b, _ := json.Marshal(Worker{ID: "pre-existing", GRPCAddr: "127.0.0.1:9100"})
	if _, err := cli.Put(ctx, prefix+"pre-existing", string(b)); err != nil {
		t.Fatal(err)
	}
	m := observability.NewMetrics(prometheus.NewRegistry())
	reg := New(cli, prefix, slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	go func() { _ = reg.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for reg.Count() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("registry snapshot did not pick up pre-existing worker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	w, ok := reg.Get("pre-existing")
	if !ok || w.GRPCAddr != "127.0.0.1:9100" {
		t.Fatalf("worker = %+v ok=%v", w, ok)
	}
	if got := testutil.ToFloat64(m.RegistryResync); got != 0 {
		t.Errorf("initial snapshot must not count as a resync, got %v", got)
	}
}
