//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/TokaiTeio666/tick-scheduler/internal/api"
	"github.com/TokaiTeio666/tick-scheduler/internal/config"
	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
	"github.com/TokaiTeio666/tick-scheduler/internal/observability"
	"github.com/TokaiTeio666/tick-scheduler/internal/schedule"
	"github.com/TokaiTeio666/tick-scheduler/internal/scheduler"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
	"github.com/TokaiTeio666/tick-scheduler/internal/worker"
)

func testSchedulerConfig(id, endpoint, prefix string) config.Scheduler {
	return config.Scheduler{
		InstanceID:              id,
		DatabaseURL:             "unused",
		EtcdEndpoints:           []string{endpoint},
		ElectionPrefix:          prefix + "election",
		ElectionTTL:             2 * time.Second,
		WorkerKeyPrefix:         prefix + "workers/",
		MaterializerConcurrency: 2,
		MaterializerBatch:       50,
		MaterializerInterval:    25 * time.Millisecond,
		RecoveryInterval:        50 * time.Millisecond,
		RecoveryBatch:           50,
		AckTimeout:              500 * time.Millisecond,
		DispatchBatch:           50,
		DispatchConcurrency:     16,
		DispatchInterval:        20 * time.Millisecond,
	}
}

// startWorkerForTest runs a real worker gRPC server + registrar against etcd.
func startWorkerForTest(t *testing.T, ctx context.Context, cli *clientv3.Client, prefix, id string) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	m := observability.NewMetrics(prometheus.NewRegistry())
	exec := worker.NewExecutor(&http.Client{Transport: &http.Transport{}}, discardLogger())
	gs := worker.NewGRPCServer(worker.NewServer(exec, discardLogger(), m))
	go func() { _ = gs.Serve(lis) }()
	reg, err := worker.NewRegistrar(cli, prefix+"workers/", worker.Registration{
		ID: id, GRPCAddr: lis.Addr().String(), StartedAt: time.Now(),
	}, 2*time.Second, discardLogger(), m)
	if err != nil {
		t.Fatalf("registrar: %v", err)
	}
	go reg.Run(ctx)
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func doJSON(t *testing.T, method, url, idemKey, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// TestEndToEndAPI drives the whole stack: API -> PostgreSQL -> leader loops
// -> gRPC worker -> HTTP callback -> result -> audit, including
// Idempotency-Key replay, retries, callback timeouts and cron + pause.
func TestEndToEndAPI(t *testing.T) {
	e := newEnv(t)
	endpoint := testEtcd(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var okHits, failHits atomic.Int32
	cb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/ok":
			okHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/ok-checked":
			okHits.Add(1)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if r.Header.Get("X-Trace") != "abc" || payload["hello"] != "world" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/fail":
			failHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow":
			time.Sleep(2 * time.Second)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer cb.Close()

	startWorkerForTest(t, ctx, e.client, e.prefix, "worker-e2e-1")
	m := observability.NewMetrics(prometheus.NewRegistry())
	cfg := testSchedulerConfig("sched-e2e-1", endpoint, e.prefix)
	sched := scheduler.New(cfg, e.store, e.client, discardLogger(), m)
	go sched.Run(ctx)

	apiSrv := api.New(e.store, discardLogger(), observability.Handler(prometheus.NewRegistry()))
	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()

	waitUntil(t, 8*time.Second, 20*time.Millisecond, "leader elected and worker registered", func() bool {
		return testutil.ToFloat64(m.Leader) == 1 && sched.Registry().Count() == 1
	})

	// --- 1) Once schedule success + Idempotency-Key replay ---
	runAt := time.Now().Add(400 * time.Millisecond)
	createBody := fmt.Sprintf(`{"name":"e2e-once-ok","kind":"once","run_at":%q,
		"callback":{"method":"POST","url":"%s/ok-checked","headers":{"X-Trace":"abc"},"body":{"hello":"world"}},
		"timeout_ms":3000,"max_attempts":3,"backoff":{"base_ms":100,"max_ms":1000}}`,
		runAt.Format(time.RFC3339Nano), cb.URL)
	resp, b := doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "e2e-key-1", createBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create schedule: status=%d body=%s", resp.StatusCode, b)
	}
	var created domain.Schedule
	if err := json.Unmarshal(b, &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == 0 || created.Status != domain.ScheduleActive || created.NextRunAt == nil {
		t.Fatalf("unexpected created schedule: %+v", created)
	}

	// Replaying the same Idempotency-Key returns the original schedule (200).
	replayBody := `{"name":"replay-should-be-ignored","kind":"once","run_at":"2030-01-01T00:00:00Z","callback":{"url":"http://127.0.0.1:1/x"}}`
	resp, b = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "e2e-key-1", replayBody)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: status=%d replayed=%q body=%s", resp.StatusCode, resp.Header.Get("Idempotent-Replayed"), b)
	}
	var replayed domain.Schedule
	if err := json.Unmarshal(b, &replayed); err != nil {
		t.Fatal(err)
	}
	if replayed.ID != created.ID || replayed.Name != "e2e-once-ok" {
		t.Fatalf("replay returned %+v, want original id=%d name=e2e-once-ok", replayed, created.ID)
	}

	var execs []domain.Execution
	waitUntil(t, 8*time.Second, 25*time.Millisecond, "once schedule succeeded", func() bool {
		_, eb := doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions?schedule_id=%d", ts.URL, created.ID), "", "")
		execs = nil
		_ = json.Unmarshal(eb, &execs)
		return len(execs) == 1 && execs[0].Status == domain.ExecutionSucceeded
	})
	if okHits.Load() != 1 {
		t.Errorf("callback hits = %d, want 1", okHits.Load())
	}
	execID := execs[0].ID

	resp, b = doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions/%d", ts.URL, execID), "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get execution: %d %s", resp.StatusCode, b)
	}
	var exec domain.Execution
	if err := json.Unmarshal(b, &exec); err != nil {
		t.Fatal(err)
	}
	if exec.AttemptCount != 1 || len(exec.Attempts) != 1 {
		t.Fatalf("execution attempts = %d/%d, want 1", exec.AttemptCount, len(exec.Attempts))
	}
	a := exec.Attempts[0]
	if a.Status != domain.AttemptSucceeded || a.AckAt == nil || a.ExecDeadline == nil || a.FinishedAt == nil ||
		a.HTTPStatus == nil || *a.HTTPStatus != 200 || a.DurationMS == nil {
		t.Errorf("attempt = %+v, want succeeded with full time tracking", a)
	}

	resp, b = doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions/%d/audit", ts.URL, execID), "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get audit: %d %s", resp.StatusCode, b)
	}
	var audit []domain.AuditEvent
	if err := json.Unmarshal(b, &audit); err != nil {
		t.Fatal(err)
	}
	evTypes := map[string]bool{}
	for _, ev := range audit {
		evTypes[ev.EventType] = true
		if ev.ActorID != "sched-e2e-1" {
			t.Errorf("audit actor = %q, want sched-e2e-1", ev.ActorID)
		}
	}
	for _, want := range []string{domain.EventAttemptDispatched, domain.EventAttemptAcked, domain.EventAttemptSucceeded, domain.EventExecutionSucceeded} {
		if !evTypes[want] {
			t.Errorf("audit missing %q (have %v)", want, evTypes)
		}
	}

	// --- 2) Retry: /fail returns 500; 2 attempts then terminal failure ---
	failRunAt := time.Now().Add(200 * time.Millisecond)
	failBody := fmt.Sprintf(`{"name":"e2e-fail","kind":"once","run_at":%q,
		"callback":{"method":"POST","url":"%s/fail"},"timeout_ms":3000,"max_attempts":2,"backoff":{"base_ms":50,"max_ms":200}}`,
		failRunAt.Format(time.RFC3339Nano), cb.URL)
	resp, b = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "", failBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create fail schedule: %d %s", resp.StatusCode, b)
	}
	var failSched domain.Schedule
	_ = json.Unmarshal(b, &failSched)
	var failExec domain.Execution
	waitUntil(t, 8*time.Second, 25*time.Millisecond, "fail schedule reaches terminal failure", func() bool {
		_, eb := doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions/%d", ts.URL, failExecIDFor(t, ts.URL, failSched.ID)), "", "")
		_ = json.Unmarshal(eb, &failExec)
		return failExec.Status == domain.ExecutionFailed
	})
	if failExec.AttemptCount != 2 || len(failExec.Attempts) != 2 {
		t.Fatalf("fail execution attempts = %d/%d, want 2", failExec.AttemptCount, len(failExec.Attempts))
	}
	if failExec.Attempts[0].FenceToken >= failExec.Attempts[1].FenceToken {
		t.Errorf("fence tokens not increasing: %d then %d", failExec.Attempts[0].FenceToken, failExec.Attempts[1].FenceToken)
	}
	for i, at := range failExec.Attempts {
		if at.Status != domain.AttemptFailed || at.HTTPStatus == nil || *at.HTTPStatus != 500 || at.ErrorCode == nil || *at.ErrorCode != domain.ErrCodeHTTPNon2xx {
			t.Errorf("attempt[%d] = %+v, want failed http_non_2xx 500", i, at)
		}
	}
	if failHits.Load() != 2 {
		t.Errorf("fail callback hits = %d, want 2", failHits.Load())
	}
	if failExec.LastError == nil || *failExec.LastError != domain.ErrCodeHTTPNon2xx {
		t.Errorf("last_error = %v, want http_non_2xx", failExec.LastError)
	}

	// --- 3) Callback timeout: timeout_ms=200 against /slow (sleeps 2s) ---
	slowRunAt := time.Now().Add(200 * time.Millisecond)
	slowBody := fmt.Sprintf(`{"name":"e2e-timeout","kind":"once","run_at":%q,
		"callback":{"method":"POST","url":"%s/slow"},"timeout_ms":200,"max_attempts":1}`,
		slowRunAt.Format(time.RFC3339Nano), cb.URL)
	resp, b = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "", slowBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create slow schedule: %d %s", resp.StatusCode, b)
	}
	var slowSched domain.Schedule
	_ = json.Unmarshal(b, &slowSched)
	var slowExec domain.Execution
	waitUntil(t, 8*time.Second, 25*time.Millisecond, "slow schedule fails with timeout", func() bool {
		_, eb := doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions/%d", ts.URL, failExecIDFor(t, ts.URL, slowSched.ID)), "", "")
		_ = json.Unmarshal(eb, &slowExec)
		return slowExec.Status == domain.ExecutionFailed
	})
	if len(slowExec.Attempts) != 1 || slowExec.Attempts[0].ErrorCode == nil || *slowExec.Attempts[0].ErrorCode != domain.ErrCodeTimeout {
		t.Fatalf("slow execution attempts = %+v, want one timeout failure", slowExec.Attempts)
	}
	if slowExec.Attempts[0].DurationMS == nil || *slowExec.Attempts[0].DurationMS > 1500 {
		t.Errorf("slow attempt duration_ms = %v, want ~200ms (callback deadline enforced)", slowExec.Attempts[0].DurationMS)
	}

	// --- 4) Cron "@every 1s" materializes repeatedly; pause stops it ---
	cronBody := fmt.Sprintf(`{"name":"e2e-cron","kind":"cron","timezone":"UTC","cron_expr":"@every 1s",
		"callback":{"method":"GET","url":"%s/ok"},"timeout_ms":3000,"max_attempts":2,"backoff":{"base_ms":50,"max_ms":200}}`, cb.URL)
	resp, b = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "", cronBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cron schedule: %d %s", resp.StatusCode, b)
	}
	var cronSched domain.Schedule
	_ = json.Unmarshal(b, &cronSched)
	countCron := func() (total, succeeded int) {
		_, eb := doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions?schedule_id=%d&limit=500", ts.URL, cronSched.ID), "", "")
		var list []domain.Execution
		_ = json.Unmarshal(eb, &list)
		for _, ex := range list {
			if ex.Status == domain.ExecutionSucceeded {
				succeeded++
			}
		}
		return len(list), succeeded
	}
	waitUntil(t, 8*time.Second, 50*time.Millisecond, "cron produces 2 succeeded executions", func() bool {
		_, ok := countCron()
		return ok >= 2
	})
	resp, b = doJSON(t, http.MethodPost, fmt.Sprintf("%s/v1/schedules/%d/pause", ts.URL, cronSched.ID), "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause: %d %s", resp.StatusCode, b)
	}
	time.Sleep(1200 * time.Millisecond) // let in-flight materialization settle
	total1, _ := countCron()
	time.Sleep(1600 * time.Millisecond)
	total2, _ := countCron()
	if total2 != total1 {
		t.Errorf("paused schedule still materializing: %d -> %d executions", total1, total2)
	}
	// Pausing twice is a state conflict.
	resp, _ = doJSON(t, http.MethodPost, fmt.Sprintf("%s/v1/schedules/%d/pause", ts.URL, cronSched.ID), "", "")
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("second pause status = %d, want 409", resp.StatusCode)
	}

	// --- 5) Validation errors are 400 ---
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "", `{"name":"bad","kind":"once","callback":{"url":"http://x/y"}}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing run_at status = %d, want 400", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodPost, ts.URL+"/v1/schedules", "", `{not json`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed json status = %d, want 400", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, ts.URL+"/v1/schedules/999999", "", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing schedule status = %d, want 404", resp.StatusCode)
	}
}

func failExecIDFor(t *testing.T, baseURL string, scheduleID int64) int64 {
	t.Helper()
	_, b := doJSON(t, http.MethodGet, fmt.Sprintf("%s/v1/executions?schedule_id=%d", baseURL, scheduleID), "", "")
	var list []domain.Execution
	if err := json.Unmarshal(b, &list); err != nil || len(list) == 0 {
		return 0
	}
	return list[0].ID
}

// TestSchedulerFailover runs two real schedulers and a worker. Counting
// callback hits and audit actor ids: after deleting the leader key, the
// other instance takes over, the old term's loops all exit, dispatches
// continue from the new instance, and no execution ever has two active
// attempts.
func TestSchedulerFailover(t *testing.T) {
	e := newEnv(t)
	endpoint := testEtcd(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer cb.Close()

	startWorkerForTest(t, ctx, e.client, e.prefix, "worker-failover-1")

	mA := observability.NewMetrics(prometheus.NewRegistry())
	mB := observability.NewMetrics(prometheus.NewRegistry())
	cfgA := testSchedulerConfig("sched-A", endpoint, e.prefix)
	cfgB := testSchedulerConfig("sched-B", endpoint, e.prefix)
	sA := scheduler.New(cfgA, e.store, e.client, discardLogger(), mA)
	sB := scheduler.New(cfgB, e.store, e.client, discardLogger(), mB)
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	go func() { defer close(doneA); sA.Run(ctx) }()
	go func() { defer close(doneB); sB.Run(ctx) }()

	waitUntil(t, 8*time.Second, 20*time.Millisecond, "one leader elected", func() bool {
		return testutil.ToFloat64(mA.Leader)+testutil.ToFloat64(mB.Leader) == 1
	})
	leaderID, otherID := "sched-A", "sched-B"
	leaderMetrics, otherMetrics := mA, mB
	if testutil.ToFloat64(mB.Leader) == 1 {
		leaderID, otherID = "sched-B", "sched-A"
		leaderMetrics, otherMetrics = mB, mA
	}
	t.Logf("initial leader: %s", leaderID)

	// Wait until the leader's registry watch loop has seen the worker.
	waitUntil(t, 5*time.Second, 20*time.Millisecond, "leader registry has the worker", func() bool {
		return testutil.ToFloat64(leaderMetrics.RegistryWorkers) == 1
	})

	next, err := schedule.NextCron("@every 1s", "UTC", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sched, _, err := e.store.CreateSchedule(ctx, postgres.CreateScheduleInput{
		Name: "failover-cron", Kind: domain.KindCron, Timezone: "UTC", CronExpr: "@every 1s",
		NextRunAt: next, CallbackMethod: "POST", CallbackURL: cb.URL + "/ok",
		TimeoutMS: 1000, MaxAttempts: 3, BackoffBaseMS: 100, BackoffMaxMS: 500,
	})
	if err != nil {
		t.Fatal(err)
	}

	succeededBy := func(actor string) int {
		qctx, qcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer qcancel()
		var n int
		if err := e.pool.QueryRow(qctx, `SELECT count(*) FROM audit_events WHERE actor_id = $1 AND event_type = 'execution.succeeded'`, actor).Scan(&n); err != nil {
			t.Fatalf("count succeeded by %s: %v", actor, err)
		}
		return n
	}
	waitUntil(t, 8*time.Second, 50*time.Millisecond, "leader executes at least one cron run", func() bool {
		return succeededBy(leaderID) >= 1
	})

	// Track the invariant continuously while we break the leader.
	var violations atomic.Int32
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if ids, err := e.store.CountActiveAttemptsPerExecution(ctx); err == nil && len(ids) > 0 {
				violations.Add(int32(len(ids)))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// Delete the leader's election key -> lease/leader lost.
	resp, err := e.client.Get(ctx, cfgA.ElectionPrefix, clientv3.WithPrefix())
	if err != nil {
		t.Fatal(err)
	}
	var leaderKey string
	for _, kv := range resp.Kvs {
		if string(kv.Value) == leaderID {
			leaderKey = string(kv.Key)
		}
	}
	if leaderKey == "" {
		t.Fatalf("leader key for %s not found in %v", leaderID, resp.Kvs)
	}
	delAt := time.Now()
	if _, err := e.client.Delete(ctx, leaderKey); err != nil {
		t.Fatal(err)
	}

	// New leader takes over.
	waitUntil(t, 5*time.Second, 15*time.Millisecond, "other instance becomes leader", func() bool {
		return testutil.ToFloat64(otherMetrics.Leader) == 1
	})
	takeover := time.Since(delAt)
	t.Logf("takeover after leader key deletion: %s", takeover)
	if takeover > 4*time.Second {
		t.Errorf("takeover took %s, want < 4s", takeover)
	}

	// Old leader's loops must all have exited (term context canceled).
	waitUntil(t, 3*time.Second, 15*time.Millisecond, "old leader loops stopped", func() bool {
		return testutil.ToFloat64(leaderMetrics.LoopRunning.WithLabelValues("materializer")) == 0 &&
			testutil.ToFloat64(leaderMetrics.LoopRunning.WithLabelValues("reclaimer")) == 0 &&
			testutil.ToFloat64(leaderMetrics.LoopRunning.WithLabelValues("dispatcher")) == 0
	})
	if testutil.ToFloat64(leaderMetrics.Leader) != 0 {
		t.Errorf("old leader gauge = %v after losing leadership, want 0", testutil.ToFloat64(leaderMetrics.Leader))
	}

	// The new leader keeps executing; audit actor_id distinguishes instances.
	waitUntil(t, 10*time.Second, 50*time.Millisecond, "new leader executes at least 2 cron runs", func() bool {
		return succeededBy(otherID) >= 2
	})

	cancel()
	for _, d := range []chan struct{}{doneA, doneB} {
		select {
		case <-d:
		case <-time.After(8 * time.Second):
			t.Fatal("scheduler did not exit after cancel")
		}
	}
	<-pollDone
	if v := violations.Load(); v > 0 {
		t.Errorf("observed %d instants with >1 active attempt for an execution", v)
	}

	qctx, qcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer qcancel()
	// No failed executions: every timeout retry succeeded with a larger token.
	var failed int
	if err := e.pool.QueryRow(qctx, `SELECT count(*) FROM executions WHERE status = 'failed'`).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != 0 {
		t.Errorf("failed executions = %d, want 0", failed)
	}
	var succeeded int
	if err := e.pool.QueryRow(qctx, `SELECT count(*) FROM executions WHERE status = 'succeeded' AND schedule_id = $1`, sched.ID).Scan(&succeeded); err != nil {
		t.Fatal(err)
	}
	if succeeded < 3 {
		t.Errorf("succeeded executions = %d, want >= 3", succeeded)
	}
	t.Logf("succeeded by %s=%d, by %s=%d, total=%d", leaderID, succeededBy(leaderID), otherID, succeededBy(otherID), succeeded)

	// Every execution has at most one attempt marked by an actor, and all
	// audit rows exist for both instances.
	var actors int
	if err := e.pool.QueryRow(qctx, `SELECT count(DISTINCT actor_id) FROM audit_events WHERE event_type = 'execution.succeeded'`).Scan(&actors); err != nil {
		t.Fatal(err)
	}
	if actors != 2 {
		t.Errorf("distinct actor_id writing execution.succeeded = %d, want 2", actors)
	}
}
