package dispatcher

import (
	"testing"

	"github.com/TokaiTeio666/tick-scheduler/internal/registry"
)

func TestPickWorkerDeterministicAndBounded(t *testing.T) {
	workers := []registry.Worker{
		{ID: "w1", GRPCAddr: "127.0.0.1:1"},
		{ID: "w2", GRPCAddr: "127.0.0.1:2"},
		{ID: "w3", GRPCAddr: "127.0.0.1:3"},
	}
	valid := map[string]bool{"w1": true, "w2": true, "w3": true}
	pick := PickWorker(workers)
	counts := map[string]int{}
	for exec := int64(1); exec <= 1000; exec++ {
		id, ok := pick(exec)
		if !ok || !valid[id] {
			t.Fatalf("pick(%d) = %q, %v", exec, id, ok)
		}
		id2, _ := pick(exec)
		if id != id2 {
			t.Fatalf("pick(%d) not deterministic: %q vs %q", exec, id, id2)
		}
		counts[id]++
	}
	if len(counts) != 3 {
		t.Fatalf("expected all 3 workers to receive work, got %v", counts)
	}
	for id, n := range counts {
		if n < 200 || n > 500 {
			t.Errorf("worker %s received %d/1000, distribution looks skewed: %v", id, n, counts)
		}
	}
}

func TestPickWorkerEmpty(t *testing.T) {
	if _, ok := PickWorker(nil)(1); ok {
		t.Fatal("expected ok=false with no workers")
	}
}
