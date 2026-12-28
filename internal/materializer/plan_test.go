package materializer

import (
	"testing"
	"time"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
	"github.com/TokaiTeio666/tick-scheduler/internal/store/postgres"
)

func strptr(s string) *string        { return &s }
func timeptr(t time.Time) *time.Time { return &t }

func TestPlanOnce(t *testing.T) {
	runAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	sc := domain.Schedule{ID: 1, Kind: domain.KindOnce, RunAt: &runAt}
	dec, err := Plan(sc, time.Date(2026, 12, 28, 10, 0, 5, 0, time.UTC))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !dec.ScheduledAt.Equal(runAt) {
		t.Errorf("ScheduledAt = %s, want %s", dec.ScheduledAt, runAt)
	}
	if dec.NextRunAt != nil {
		t.Errorf("NextRunAt = %s, want nil", dec.NextRunAt)
	}
	if dec.NewStatus != domain.ScheduleCompleted {
		t.Errorf("NewStatus = %s, want completed", dec.NewStatus)
	}
}

func TestPlanCron(t *testing.T) {
	claimed := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	sc := domain.Schedule{
		ID: 2, Kind: domain.KindCron, Timezone: "Asia/Shanghai",
		CronExpr: strptr("0 9 * * *"), NextRunAt: timeptr(claimed),
	}
	now := time.Date(2026, 12, 28, 0, 30, 0, 0, time.UTC) // 08:30 Shanghai, overdue by 30m
	dec, err := Plan(sc, now)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !dec.ScheduledAt.Equal(claimed) {
		t.Errorf("ScheduledAt = %s, want claimed next_run_at %s", dec.ScheduledAt, claimed)
	}
	wantNext := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC) // 09:00 Shanghai
	if dec.NextRunAt == nil || !dec.NextRunAt.Equal(wantNext) {
		t.Errorf("NextRunAt = %v, want %s", dec.NextRunAt, wantNext)
	}
	if dec.NewStatus != domain.ScheduleActive {
		t.Errorf("NewStatus = %s, want active", dec.NewStatus)
	}
}

func TestPlanCronSkipsMissedOccurrences(t *testing.T) {
	// Misfire policy: skip. A schedule that missed 3 days only materializes the
	// one claimed occurrence and jumps to the next future fire time.
	claimed := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 0, 30, 0, 0, time.UTC)
	sc := domain.Schedule{ID: 3, Kind: domain.KindCron, Timezone: "UTC", CronExpr: strptr("0 9 * * *"), NextRunAt: timeptr(claimed)}
	dec, err := Plan(sc, now)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	if dec.NextRunAt == nil || !dec.NextRunAt.Equal(want) {
		t.Fatalf("NextRunAt = %v, want %s (skip missed days)", dec.NextRunAt, want)
	}
}

func TestPlanErrors(t *testing.T) {
	now := time.Now()
	bad := []domain.Schedule{
		{ID: 1, Kind: domain.KindOnce},
		{ID: 2, Kind: domain.KindCron, Timezone: "UTC"},
		{ID: 3, Kind: domain.KindCron, Timezone: "UTC", CronExpr: strptr("bad"), NextRunAt: timeptr(now)},
		{ID: 4, Kind: domain.KindCron, Timezone: "Bad/Zone", CronExpr: strptr("* * * * *"), NextRunAt: timeptr(now)},
		{ID: 5, Kind: "weekly", Timezone: "UTC"},
	}
	for _, sc := range bad {
		if _, err := Plan(sc, now); err == nil {
			t.Errorf("schedule %d (%s): expected error", sc.ID, sc.Kind)
		}
	}
}

var _ = postgres.MaterializeDecision{}
