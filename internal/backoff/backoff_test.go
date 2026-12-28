package backoff

import (
	"testing"
	"time"
)

func TestBaseDelay(t *testing.T) {
	cases := []struct {
		base, max int64
		attempt   int
		want      time.Duration
	}{
		{100, 1000, 1, 100 * time.Millisecond},
		{100, 1000, 2, 200 * time.Millisecond},
		{100, 1000, 3, 400 * time.Millisecond},
		{100, 1000, 4, 800 * time.Millisecond},
		{100, 1000, 5, 1000 * time.Millisecond}, // capped at max
		{100, 1000, 60, 1000 * time.Millisecond},
		{100, 1000, 0, 100 * time.Millisecond}, // attempt clamps to 1
		{0, 1000, 3, 0},
		{50, 50, 1, 50 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := BaseDelay(tc.base, tc.max, tc.attempt); got != tc.want {
			t.Errorf("BaseDelay(%d,%d,%d) = %s, want %s", tc.base, tc.max, tc.attempt, got, tc.want)
		}
	}
}

func TestEqualJitterBounds(t *testing.T) {
	base := 1000 * time.Millisecond
	if got := EqualJitter(base, 0); got != 500*time.Millisecond {
		t.Errorf("r=0 -> %s, want 500ms", got)
	}
	if got := EqualJitter(base, 0.5); got != 750*time.Millisecond {
		t.Errorf("r=0.5 -> %s, want 750ms", got)
	}
	if got := EqualJitter(base, 1); got != 1000*time.Millisecond {
		t.Errorf("r=1 -> %s, want 1000ms", got)
	}
}

func TestDelayWithinEqualJitterRange(t *testing.T) {
	for attempt := 1; attempt <= 8; attempt++ {
		base := BaseDelay(100, 1000, attempt)
		for i := 0; i < 50; i++ {
			d := Delay(100, 1000, attempt)
			if d < base/2 || d > base {
				t.Fatalf("attempt %d: delay %s outside [%s, %s]", attempt, d, base/2, base)
			}
		}
	}
}
