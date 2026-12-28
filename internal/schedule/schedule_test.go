package schedule

import (
	"testing"
	"time"
)

func TestNextCronUsesIANATimezone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	// 2026-12-28 00:00 UTC == 2026-12-28 08:00 in Asia/Shanghai.
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	next, err := NextCron("0 9 * * *", "Asia/Shanghai", now)
	if err != nil {
		t.Fatalf("NextCron: %v", err)
	}
	want := time.Date(2026, 12, 28, 9, 0, 0, 0, shanghai)
	if !next.Equal(want) {
		t.Fatalf("next = %s, want %s", next, want)
	}
	if next.Location().String() != "Asia/Shanghai" {
		t.Fatalf("next location = %s, want Asia/Shanghai", next.Location())
	}

	// The same instant in UTC is 01:00; the UTC interpretation of "0 9 * * *"
	// would be 09:00 UTC, i.e. 8 hours later.
	utcNext, err := NextCron("0 9 * * *", "UTC", now)
	if err != nil {
		t.Fatalf("NextCron UTC: %v", err)
	}
	if got := utcNext.Sub(next); got != 8*time.Hour {
		t.Fatalf("UTC vs Shanghai delta = %s, want 8h", got)
	}
}

func TestNextCronDSTTransitions(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	// 2026-03-08: US spring forward (02:00 -> 03:00). 09:00 is EDT (UTC-4).
	before := time.Date(2026, 3, 7, 9, 0, 0, 0, ny)
	next, err := NextCron("0 9 * * *", "America/New_York", before)
	if err != nil {
		t.Fatalf("NextCron spring: %v", err)
	}
	if want := time.Date(2026, 3, 8, 9, 0, 0, 0, ny); !next.Equal(want) {
		t.Fatalf("spring forward next = %s, want %s", next, want)
	}
	if got := next.UTC().Format(time.RFC3339); got != "2026-03-08T13:00:00Z" {
		t.Fatalf("spring forward UTC = %s, want 13:00Z (EDT)", got)
	}
	if d := next.Sub(before); d != 23*time.Hour {
		t.Fatalf("wall-clock daily fire across spring forward = %s, want 23h", d)
	}

	// 2026-11-01: US fall back. 09:00 is EST (UTC-5).
	beforeFall := time.Date(2026, 10, 31, 9, 0, 0, 0, ny)
	nextFall, err := NextCron("0 9 * * *", "America/New_York", beforeFall)
	if err != nil {
		t.Fatalf("NextCron fall: %v", err)
	}
	if got := nextFall.UTC().Format(time.RFC3339); got != "2026-11-01T14:00:00Z" {
		t.Fatalf("fall back UTC = %s, want 14:00Z (EST)", got)
	}
	if d := nextFall.Sub(beforeFall); d != 25*time.Hour {
		t.Fatalf("wall-clock daily fire across fall back = %s, want 25h", d)
	}
}

func TestNextCronDescriptor(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	next, err := NextCron("@every 1s", "UTC", now)
	if err != nil {
		t.Fatalf("NextCron @every: %v", err)
	}
	if !next.After(now) || next.Sub(now) > 2*time.Second {
		t.Fatalf("next = %s, want within (now, now+2s]", next)
	}
}

func TestNextCronErrors(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name, expr, tz string
	}{
		{"empty expr", "", "UTC"},
		{"bad expr", "not a cron", "UTC"},
		{"too many fields", "* * * * * *", "UTC"},
		{"bad tz", "* * * * *", "Mars/Olympus"},
		{"empty tz", "* * * * *", ""},
	}
	for _, tc := range cases {
		if _, err := NextCron(tc.expr, tc.tz, now); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}
