// Package backoff defines the retry backoff schedule shared by the result
// path (Go) and the reclaim CTE (SQL). Both sides use the same formula:
//
//	base_delay = min(max_ms, base_ms * 2^(attempt_no-1))
//	delay      = base_delay * (0.5 + rand*0.5)        // equal jitter
package backoff

import (
	"math/rand/v2"
	"time"
)

// BaseDelay returns the un-jittered delay for the given attempt number
// (1-based): min(maxMS, baseMS * 2^(attempt-1)).
func BaseDelay(baseMS, maxMS int64, attempt int) time.Duration {
	if baseMS <= 0 {
		return 0
	}
	if attempt < 1 {
		attempt = 1
	}
	d := baseMS
	for i := 1; i < attempt; i++ {
		if d >= maxMS {
			break
		}
		d *= 2
	}
	if d > maxMS {
		d = maxMS
	}
	return time.Duration(d) * time.Millisecond
}

// EqualJitter applies equal jitter to the base delay: the result lies in
// [base/2, base].
func EqualJitter(base time.Duration, r float64) time.Duration {
	return time.Duration(float64(base) * (0.5 + r*0.5))
}

// Delay returns a jittered backoff delay for the given attempt number.
func Delay(baseMS, maxMS int64, attempt int) time.Duration {
	return EqualJitter(BaseDelay(baseMS, maxMS, attempt), rand.Float64())
}
