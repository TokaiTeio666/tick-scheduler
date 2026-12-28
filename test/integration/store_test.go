//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
	"github.com/TokaiTeio666/tick-scheduler/internal/materializer"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

func onceInput(name string, runAt time.Time, key string) postgres.CreateScheduleInput {
	in := postgres.CreateScheduleInput{
		Name: name, Kind: domain.KindOnce, Timezone: "UTC",
		RunAt: &runAt, NextRunAt: runAt,
		CallbackMethod: "POST", CallbackURL: "http://127.0.0.1:1/ok",
		TimeoutMS: 1000, MaxAttempts: 1, BackoffBaseMS: 100, BackoffMaxMS: 1000,
	}
	if key != "" {
		in.IdempotencyKey = key
	}
	return in
}

func cronInput(name, expr, tz string, nextRunAt time.Time) postgres.CreateScheduleInput {
	return postgres.CreateScheduleInput{
		Name: name, Kind: domain.KindCron, Timezone: tz, CronExpr: expr, NextRunAt: nextRunAt,
		CallbackMethod: "POST", CallbackURL: "http://127.0.0.1:1/ok",
		TimeoutMS: 1000, MaxAttempts: 1, BackoffBaseMS: 100, BackoffMaxMS: 1000,
	}
}

// TestMaterializeConsistencyAndIdempotency covers the materialization
// baseline invariants: 4 concurrent materializers over 1000 due schedules
// produce exactly one execution per schedule, zero duplicates, and a replayed
// Idempotency-Key never yields a second execution.
func TestMaterializeConsistencyAndIdempotency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const n = 1000
	now := time.Now()
	for i := 0; i < n; i++ {
		due := now.Add(-time.Duration(i+1) * time.Second)
		var err error
		if i%2 == 0 {
			_, _, err = e.store.CreateSchedule(ctx, onceInput(fmt.Sprintf("once-%d", i), due, ""))
		} else {
			_, _, err = e.store.CreateSchedule(ctx, cronInput(fmt.Sprintf("cron-%d", i), "* * * * *", "UTC", due))
		}
		if err != nil {
			t.Fatalf("seed schedule %d: %v", i, err)
		}
	}

	var claimed, created, duplicates atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				res, err := e.store.MaterializeBatch(ctx, 50, time.Now(), materializer.Plan)
				if err != nil {
					errCh <- err
					return
				}
				claimed.Add(int64(res.Claimed))
				created.Add(int64(res.Created))
				duplicates.Add(int64(res.Duplicates))
				if res.Claimed < 50 {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("materialize: %v", err)
	}

	if got := claimed.Load(); got != n {
		t.Errorf("claimed = %d, want %d", got, n)
	}
	if got := created.Load(); got != n {
		t.Errorf("created = %d, want %d", got, n)
	}
	if got := duplicates.Load(); got != 0 {
		t.Errorf("duplicates = %d, want 0", got)
	}

	var execCount, dupGroups, completedOnce int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM executions`).Scan(&execCount); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM executions GROUP BY schedule_id, scheduled_at HAVING count(*) > 1) d`).Scan(&dupGroups); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM schedules WHERE kind = 'once' AND status = 'completed' AND next_run_at IS NULL`).Scan(&completedOnce); err != nil {
		t.Fatal(err)
	}
	if execCount != n {
		t.Errorf("executions = %d, want %d", execCount, n)
	}
	if dupGroups != 0 {
		t.Errorf("duplicate (schedule_id, scheduled_at) groups = %d, want 0", dupGroups)
	}
	if completedOnce != n/2 {
		t.Errorf("completed once schedules = %d, want %d", completedOnce, n/2)
	}
	var cronDue int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM schedules WHERE kind = 'cron' AND (status <> 'active' OR next_run_at <= now())`).Scan(&cronDue); err != nil {
		t.Fatal(err)
	}
	if cronDue != 0 {
		t.Errorf("cron schedules without a future next_run_at = %d, want 0", cronDue)
	}

	// A second pass finds nothing due and creates nothing.
	res, err := e.store.MaterializeBatch(ctx, 50, time.Now(), materializer.Plan)
	if err != nil {
		t.Fatal(err)
	}
	if res.Claimed != 0 || res.Created != 0 {
		t.Errorf("second pass claimed=%d created=%d, want 0/0", res.Claimed, res.Created)
	}

	// Idempotency-Key replay: the second create returns the original schedule.
	runAt := time.Now().Add(-time.Second)
	s1, replayed, err := e.store.CreateSchedule(ctx, onceInput("idem-once", runAt, "idem-key-1"))
	if err != nil || replayed {
		t.Fatalf("first create: replayed=%v err=%v", replayed, err)
	}
	s2, replayed, err := e.store.CreateSchedule(ctx, onceInput("idem-once-replay", runAt.Add(time.Hour), "idem-key-1"))
	if err != nil || !replayed {
		t.Fatalf("replay create: replayed=%v err=%v", replayed, err)
	}
	if s1.ID != s2.ID {
		t.Fatalf("replay returned schedule %d, want original %d", s2.ID, s1.ID)
	}
	if _, err := e.store.MaterializeBatch(ctx, 50, time.Now(), materializer.Plan); err != nil {
		t.Fatal(err)
	}
	var idemExecs int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM executions WHERE idempotency_key = 'idem-key-1' AND schedule_id = $1`, s1.ID).Scan(&idemExecs); err != nil {
		t.Fatal(err)
	}
	if idemExecs != 1 {
		t.Errorf("executions for replayed Idempotency-Key = %d, want 1", idemExecs)
	}
	// A cron schedule created with an Idempotency-Key must still fire every
	// occurrence: only the schedule creation is idempotent, the scheduler's
	// executions must not collide on executions_idem_key_uq.
	cronIdem, replayed, err := e.store.CreateSchedule(ctx, cronInput("cron-idem", "* * * * *", "UTC", time.Now().Add(time.Hour)))
	if err != nil || replayed {
		t.Fatalf("create cron with key: %v replayed=%v", err, replayed)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE schedules SET idempotency_key = 'cron-idem-key' WHERE id = $1`, cronIdem.ID); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		if _, err := e.pool.Exec(ctx, `UPDATE schedules SET next_run_at = now() - interval '1 second' WHERE id = $1`, cronIdem.ID); err != nil {
			t.Fatal(err)
		}
		res, err := e.store.MaterializeBatch(ctx, 50, time.Now(), materializer.Plan)
		if err != nil {
			t.Fatalf("materialize cron-idem round %d: %v", round, err)
		}
		if res.Claimed != 1 || res.Created != 1 || res.Duplicates != 0 {
			t.Fatalf("cron-idem round %d: claimed=%d created=%d duplicates=%d, want 1/1/0", round, res.Claimed, res.Created, res.Duplicates)
		}
	}
	var cronExecs int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM executions WHERE schedule_id = $1`, cronIdem.ID).Scan(&cronExecs); err != nil {
		t.Fatal(err)
	}
	if cronExecs != 2 {
		t.Errorf("cron schedule with Idempotency-Key produced %d executions over 2 occurrences, want 2", cronExecs)
	}

	// Even a direct insert with the same Idempotency-Key is rejected by the
	// partial unique index: no second execution can ever exist.
	_, err = e.pool.Exec(ctx, `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at, idempotency_key)
		VALUES ($1, now(), 'pending', now(), 'idem-key-1')`, s1.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "executions_idem_key_uq" {
		t.Errorf("duplicate idempotency key insert error = %v, want 23505 executions_idem_key_uq", err)
	}
}

// TestDatabaseConstraints verifies the invariants pushed into PostgreSQL.
func TestDatabaseConstraints(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sched, _, err := e.store.CreateSchedule(ctx, onceInput("constraints", time.Now(), ""))
	if err != nil {
		t.Fatal(err)
	}
	var execID, exec2ID int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at) VALUES ($1, now(), 'pending', now()) RETURNING id`, sched.ID).Scan(&execID); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO executions (schedule_id, scheduled_at, status, next_attempt_at) VALUES ($1, now() + interval '1 second', 'pending', now()) RETURNING id`, sched.ID).Scan(&exec2ID); err != nil {
		t.Fatal(err)
	}
	var fence1 int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline)
		VALUES ($1, 1, 'pending_ack', 'w1', now() + interval '5 seconds') RETURNING fence_token`, execID).Scan(&fence1); err != nil {
		t.Fatal(err)
	}

	// 1) A second active attempt for the same execution violates attempts_one_active_uq.
	_, err = e.pool.Exec(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline)
		VALUES ($1, 2, 'pending_ack', 'w2', now() + interval '5 seconds')`, execID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "attempts_one_active_uq" {
		t.Errorf("second active attempt error = %v, want 23505 attempts_one_active_uq", err)
	}

	// 1b) Same execution, RUNNING second attempt is also rejected.
	_, err = e.pool.Exec(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline, ack_at, exec_deadline)
		VALUES ($1, 2, 'running', 'w2', now() + interval '5 seconds', now(), now() + interval '10 seconds')`, execID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "attempts_one_active_uq" {
		t.Errorf("second running attempt error = %v, want 23505 attempts_one_active_uq", err)
	}

	// 2) Status <-> time field CHECK: pending_ack must not have ack_at.
	_, err = e.pool.Exec(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline, ack_at)
		VALUES ($1, 1, 'pending_ack', 'w1', now() + interval '5 seconds', now())`, exec2ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("pending_ack with ack_at error = %v, want 23514 check_violation", err)
	}

	// 3) Terminal attempt must have finished_at (and ack_at for succeeded).
	_, err = e.pool.Exec(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline, ack_at, exec_deadline)
		VALUES ($1, 1, 'succeeded', 'w1', now() + interval '5 seconds', now(), now() + interval '10 seconds')`, exec2ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("succeeded without finished_at error = %v, want 23514 check_violation", err)
	}

	// 4) ack_timeout with NULL ack_at and set finished_at satisfies every CHECK.
	if _, err := e.pool.Exec(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline, finished_at)
		VALUES ($1, 1, 'ack_timeout', 'w1', now() + interval '5 seconds', now())`, exec2ID); err != nil {
		t.Errorf("valid ack_timeout attempt rejected: %v", err)
	}

	// 5) fence_token is monotonic (IDENTITY): the next insert gets a larger token.
	var fence2 int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO attempts (execution_id, attempt_no, status, worker_id, ack_deadline, ack_at, exec_deadline, finished_at)
		VALUES ($1, 2, 'succeeded', 'w1', now() + interval '5 seconds', now(), now() + interval '10 seconds', now()) RETURNING fence_token`, exec2ID).Scan(&fence2); err != nil {
		t.Fatalf("insert terminal attempt: %v", err)
	}
	if fence2 <= fence1 {
		t.Errorf("fence_token not monotonic: %d then %d", fence1, fence2)
	}
}

// TestReclaimCTE covers both timeout classes of the single-statement reclaim
// CTE: ACK timeout then retry with a larger fencing token, then execution
// timeout on the last attempt leading to terminal failure; audit actor_id
// distinguishes the scheduler instance of each decision.
func TestReclaimCTE(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := onceInput("reclaim", time.Now().Add(-time.Second), "")
	in.MaxAttempts = 2
	in.BackoffBaseMS = 100
	in.BackoffMaxMS = 1000
	if _, _, err := e.store.CreateSchedule(ctx, in); err != nil {
		t.Fatal(err)
	}
	res, err := e.store.MaterializeBatch(ctx, 10, time.Now(), materializer.Plan)
	if err != nil || res.Created != 1 {
		t.Fatalf("materialize: res=%+v err=%v", res, err)
	}

	// --- Attempt 1: dispatched by scheduler "sched-A", never ACKed ---
	items, err := e.store.ClaimForDispatch(ctx, 10, 2*time.Second, "sched-A", pickAlways("w1"))
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: items=%d err=%v", len(items), err)
	}
	fence1 := items[0].FenceToken
	if _, err := e.pool.Exec(ctx, `UPDATE attempts SET dispatched_at = now() - interval '10 seconds', ack_deadline = now() - interval '1 second' WHERE fence_token = $1`, fence1); err != nil {
		t.Fatal(err)
	}
	rr, err := e.store.ReclaimExpired(ctx, "sched-A", 10)
	if err != nil {
		t.Fatalf("reclaim ack timeout: %v", err)
	}
	if rr.AckTimeouts != 1 || rr.ExecTimeouts != 0 || rr.Retried != 1 || rr.Failed != 0 {
		t.Fatalf("reclaim result = %+v, want AckTimeouts=1 Retried=1", rr)
	}

	exec, err := e.store.GetExecution(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if exec.Status != domain.ExecutionPending || exec.AttemptCount != 1 || exec.NextAttemptAt == nil || exec.FinishedAt != nil {
		t.Fatalf("execution after ack timeout = %+v", exec)
	}
	a1 := exec.Attempts[0]
	if a1.Status != domain.AttemptAckTimeout || a1.AckAt != nil || a1.ExecDeadline != nil || a1.FinishedAt == nil || a1.DurationMS != nil {
		t.Fatalf("attempt1 after ack timeout = %+v", a1)
	}
	var delayMS float64
	if err := e.pool.QueryRow(ctx, `SELECT extract(epoch FROM next_attempt_at - now()) * 1000 FROM executions WHERE id = 1`).Scan(&delayMS); err != nil {
		t.Fatal(err)
	}
	// Backoff for attempt 1: base 100ms with equal jitter => [50ms, 100ms] from reclaim time.
	if delayMS < -50 || delayMS > 150 {
		t.Errorf("retry delay = %.1fms, want within about [50,100]ms of now", delayMS)
	}

	audit, err := e.store.ListAudit(ctx, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]domain.AuditEvent{}
	for _, ev := range audit {
		types[ev.EventType] = ev
	}
	for _, want := range []string{domain.EventAttemptDispatched, domain.EventAttemptAckTimeout, domain.EventExecutionRetry} {
		if _, ok := types[want]; !ok {
			t.Errorf("missing audit event %q in %v", want, keys(types))
		}
	}
	if types[domain.EventAttemptAckTimeout].ActorID != "sched-A" || types[domain.EventExecutionRetry].ActorID != "sched-A" {
		t.Errorf("reclaim audit actor_id = %q, want sched-A", types[domain.EventAttemptAckTimeout].ActorID)
	}
	var retryDetail map[string]any
	if err := json.Unmarshal(types[domain.EventExecutionRetry].Detail, &retryDetail); err != nil {
		t.Fatal(err)
	}
	if retryDetail["reason"] != "ack_timeout" {
		t.Errorf("retry reason = %v, want ack_timeout", retryDetail["reason"])
	}
	if got, ok := retryDetail["backoff_base_ms"].(float64); !ok || got != 100 {
		t.Errorf("retry detail backoff_base_ms = %v, want 100", retryDetail["backoff_base_ms"])
	}

	// --- Attempt 2: dispatched by scheduler "sched-B" (failover), ACKed, then times out ---
	if _, err := e.pool.Exec(ctx, `UPDATE executions SET next_attempt_at = now() - interval '1 second' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	items, err = e.store.ClaimForDispatch(ctx, 10, 2*time.Second, "sched-B", pickAlways("w2"))
	if err != nil || len(items) != 1 {
		t.Fatalf("second claim: items=%d err=%v", len(items), err)
	}
	fence2 := items[0].FenceToken
	if fence2 <= fence1 {
		t.Fatalf("fence token did not increase: %d -> %d", fence1, fence2)
	}
	if items[0].AttemptNo != 2 {
		t.Fatalf("attempt_no = %d, want 2", items[0].AttemptNo)
	}
	applied, err := e.store.MarkAcked(ctx, fence2, time.Now(), time.Second, "sched-B")
	if err != nil || !applied {
		t.Fatalf("mark acked: applied=%v err=%v", applied, err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE attempts SET ack_at = now() - interval '3 seconds', exec_deadline = now() - interval '1 second' WHERE fence_token = $1`, fence2); err != nil {
		t.Fatal(err)
	}
	rr, err = e.store.ReclaimExpired(ctx, "sched-B", 10)
	if err != nil {
		t.Fatalf("reclaim exec timeout: %v", err)
	}
	if rr.AckTimeouts != 0 || rr.ExecTimeouts != 1 || rr.Retried != 0 || rr.Failed != 1 {
		t.Fatalf("reclaim result = %+v, want ExecTimeouts=1 Failed=1", rr)
	}

	exec, err = e.store.GetExecution(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if exec.Status != domain.ExecutionFailed || exec.FinishedAt == nil || exec.LastError == nil || *exec.LastError != domain.ErrCodeExecTimeout {
		t.Fatalf("execution after exec timeout = %+v", exec)
	}
	a2 := exec.Attempts[1]
	if a2.Status != domain.AttemptExecTimeout || a2.AckAt == nil || a2.ExecDeadline == nil || a2.FinishedAt == nil || a2.DurationMS == nil {
		t.Fatalf("attempt2 after exec timeout = %+v", a2)
	}
	if *a2.DurationMS < 1500 {
		t.Errorf("exec_timeout duration_ms = %d, want about 3000 (now - ack_at)", *a2.DurationMS)
	}

	audit, err = e.store.ListAudit(ctx, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	actorsByType := map[string]string{}
	for _, ev := range audit {
		if ev.EventType == domain.EventAttemptExecTimeout || ev.EventType == domain.EventExecutionFailed {
			actorsByType[ev.EventType] = ev.ActorID
		}
	}
	if actorsByType[domain.EventAttemptExecTimeout] != "sched-B" || actorsByType[domain.EventExecutionFailed] != "sched-B" {
		t.Errorf("exec timeout audit actors = %v, want sched-B", actorsByType)
	}
	if actorsByType[domain.EventAttemptExecTimeout] == types[domain.EventAttemptAckTimeout].ActorID {
		t.Errorf("actor_id does not distinguish scheduler instances: both %q", actorsByType[domain.EventAttemptExecTimeout])
	}

	// No active attempt remains, and nothing is reclaimed twice.
	if ids, err := e.store.CountActiveAttemptsPerExecution(ctx); err != nil || len(ids) != 0 {
		t.Errorf("active attempts per execution = %v err=%v, want none", ids, err)
	}
	rr, err = e.store.ReclaimExpired(ctx, "sched-B", 10)
	if err != nil || rr.AckTimeouts+rr.ExecTimeouts != 0 {
		t.Errorf("second reclaim = %+v err=%v, want no-op", rr, err)
	}
}

// TestApplyResultFencingAndBackoff covers the result path: stale fence tokens
// are rejected, failures schedule jittered backoff retries, success
// finalizes, and old attempts can never overwrite newer state.
func TestApplyResultFencingAndBackoff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := onceInput("result", time.Now().Add(-time.Second), "")
	in.MaxAttempts = 3
	in.BackoffBaseMS = 200
	in.BackoffMaxMS = 1000
	if _, _, err := e.store.CreateSchedule(ctx, in); err != nil {
		t.Fatal(err)
	}
	if res, err := e.store.MaterializeBatch(ctx, 10, time.Now(), materializer.Plan); err != nil || res.Created != 1 {
		t.Fatalf("materialize: %+v %v", res, err)
	}
	items, err := e.store.ClaimForDispatch(ctx, 10, 2*time.Second, "sched-A", pickAlways("w1"))
	if err != nil || len(items) != 1 {
		t.Fatal(err)
	}
	fence1 := items[0].FenceToken

	ok, err := e.store.MarkAcked(ctx, fence1, time.Now(), time.Second, "sched-A")
	if err != nil || !ok {
		t.Fatalf("mark acked: %v %v", ok, err)
	}
	// Marking the same attempt acked twice is a fenced no-op.
	if ok, err := e.store.MarkAcked(ctx, fence1, time.Now(), time.Second, "sched-A"); err != nil || ok {
		t.Errorf("second MarkAcked = %v, %v; want false, nil", ok, err)
	}

	// Unknown / future fence token cannot touch this attempt.
	out, err := e.store.ApplyResult(ctx, "sched-A", postgres.ResultInput{
		FenceToken: fence1 + 1000, Success: true, HTTPStatus: 200, DurationMS: 5, Now: time.Now(),
	})
	if err != nil || out.Applied {
		t.Fatalf("stale fence token result: applied=%v err=%v, want rejected", out.Applied, err)
	}

	// Failure -> retry with backoff (attempt 1 => base 200ms with equal jitter).
	out, err = e.store.ApplyResult(ctx, "sched-A", postgres.ResultInput{
		FenceToken: fence1, Success: false, HTTPStatus: 500, ErrorCode: domain.ErrCodeHTTPNon2xx,
		ErrorMessage: "HTTP 500", DurationMS: 12, Now: time.Now(),
	})
	if err != nil || !out.Applied || out.AttemptStatus != domain.AttemptFailed || out.ExecutionStatus != domain.ExecutionPending {
		t.Fatalf("failed result outcome = %+v err=%v", out, err)
	}
	if out.RetryBaseMS != 200 || out.NextAttemptAt == nil {
		t.Fatalf("retry outcome = %+v, want base 200ms and next_attempt_at", out)
	}
	var delayMS float64
	if err := e.pool.QueryRow(ctx, `SELECT extract(epoch FROM next_attempt_at - now()) * 1000 FROM executions WHERE id = 1`).Scan(&delayMS); err != nil {
		t.Fatal(err)
	}
	if delayMS < -50 || delayMS > 250 {
		t.Errorf("retry delay = %.1fms, want within about [100,200]ms of now", delayMS)
	}
	exec, _ := e.store.GetExecution(ctx, 1)
	if exec.Status != domain.ExecutionPending || exec.AttemptCount != 1 {
		t.Fatalf("execution after failed attempt = %+v", exec)
	}
	a1 := exec.Attempts[0]
	if a1.Status != domain.AttemptFailed || a1.HTTPStatus == nil || *a1.HTTPStatus != 500 ||
		a1.ErrorCode == nil || *a1.ErrorCode != domain.ErrCodeHTTPNon2xx || a1.DurationMS == nil || *a1.DurationMS != 12 {
		t.Fatalf("attempt1 after failed result = %+v", a1)
	}

	// Attempt 2 succeeds.
	if _, err := e.pool.Exec(ctx, `UPDATE executions SET next_attempt_at = now() - interval '1 second' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	items, err = e.store.ClaimForDispatch(ctx, 10, 2*time.Second, "sched-A", pickAlways("w2"))
	if err != nil || len(items) != 1 {
		t.Fatal(err)
	}
	fence2 := items[0].FenceToken
	if fence2 <= fence1 || items[0].AttemptNo != 2 {
		t.Fatalf("attempt2 fence=%d no=%d", fence2, items[0].AttemptNo)
	}
	if ok, err := e.store.MarkAcked(ctx, fence2, time.Now(), time.Second, "sched-A"); err != nil || !ok {
		t.Fatalf("mark acked 2: %v %v", ok, err)
	}

	// A late duplicate result from the old attempt is fenced out.
	out, err = e.store.ApplyResult(ctx, "sched-A", postgres.ResultInput{
		FenceToken: fence1, Success: true, HTTPStatus: 200, DurationMS: 1, Now: time.Now(),
	})
	if err != nil || out.Applied {
		t.Fatalf("late old-attempt result: applied=%v err=%v, want rejected", out.Applied, err)
	}

	out, err = e.store.ApplyResult(ctx, "sched-B", postgres.ResultInput{
		FenceToken: fence2, Success: true, HTTPStatus: 204, DurationMS: 7, Now: time.Now(),
	})
	if err != nil || !out.Applied || out.AttemptStatus != domain.AttemptSucceeded || out.ExecutionStatus != domain.ExecutionSucceeded {
		t.Fatalf("success result outcome = %+v err=%v", out, err)
	}
	exec, _ = e.store.GetExecution(ctx, 1)
	if exec.Status != domain.ExecutionSucceeded || exec.FinishedAt == nil || exec.AttemptCount != 2 || exec.LastError != nil {
		t.Fatalf("execution after success = %+v", exec)
	}
	if exec.Attempts[1].Status != domain.AttemptSucceeded || exec.Attempts[1].HTTPStatus == nil || *exec.Attempts[1].HTTPStatus != 204 {
		t.Fatalf("attempt2 after success = %+v", exec.Attempts[1])
	}

	// Replaying the same result again is rejected (attempt no longer running).
	out, err = e.store.ApplyResult(ctx, "sched-B", postgres.ResultInput{
		FenceToken: fence2, Success: true, HTTPStatus: 204, DurationMS: 7, Now: time.Now(),
	})
	if err != nil || out.Applied {
		t.Fatalf("duplicate result: applied=%v err=%v, want rejected", out.Applied, err)
	}

	audit, err := e.store.ListAudit(ctx, 1, 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, ev := range audit {
		seen[ev.EventType] = true
	}
	for _, want := range []string{
		domain.EventAttemptDispatched, domain.EventAttemptAcked, domain.EventAttemptFailed,
		domain.EventExecutionRetry, domain.EventAttemptSucceeded, domain.EventExecutionSucceeded,
	} {
		if !seen[want] {
			t.Errorf("missing audit event %q, have %v", want, keys2(seen))
		}
	}
}

// TestReclaimExhaustedImmediately: when max_attempts is already reached, the
// first ACK timeout terminates the execution.
func TestReclaimExhaustedImmediately(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := onceInput("reclaim-exhausted", time.Now().Add(-time.Second), "")
	in.MaxAttempts = 1
	if _, _, err := e.store.CreateSchedule(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.MaterializeBatch(ctx, 10, time.Now(), materializer.Plan); err != nil {
		t.Fatal(err)
	}
	items, err := e.store.ClaimForDispatch(ctx, 10, 2*time.Second, "sched-A", pickAlways("w1"))
	if err != nil || len(items) != 1 {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE attempts SET dispatched_at = now() - interval '10 seconds', ack_deadline = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	rr, err := e.store.ReclaimExpired(ctx, "sched-A", 10)
	if err != nil || rr.AckTimeouts != 1 || rr.Failed != 1 || rr.Retried != 0 {
		t.Fatalf("reclaim = %+v err=%v, want AckTimeouts=1 Failed=1", rr, err)
	}
	exec, _ := e.store.GetExecution(ctx, 1)
	if exec.Status != domain.ExecutionFailed || exec.FinishedAt == nil || *exec.LastError != "ack_timeout" {
		t.Fatalf("execution = %+v, want failed with ack_timeout", exec)
	}
}

func keys(m map[string]domain.AuditEvent) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func keys2(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
