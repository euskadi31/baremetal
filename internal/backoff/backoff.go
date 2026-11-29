// Package backoff implements bounded exponential backoff with jitter.
package backoff

import (
	"math"
	"math/rand/v2"
	"time"
)

// Policy describes an exponential backoff schedule.
type Policy struct {
	Base   time.Duration // delay for attempt 0
	Max    time.Duration // upper bound before jitter
	Factor float64       // growth per attempt (>1)
	// Jitter in [0,1]: the delay is multiplied by a random factor in
	// [1-Jitter, 1]. 0 disables jitter.
	Jitter float64
	// Rand returns a float in [0,1); defaults to math/rand/v2. Tests inject a
	// deterministic source.
	Rand func() float64
}

// Default returns 1s → 2m, doubling, with 20% jitter.
func Default() Policy {
	return Policy{Base: time.Second, Max: 2 * time.Minute, Factor: 2, Jitter: 0.2}
}

// Delay returns the wait before retry number attempt (0-based). It never
// exceeds Max and never returns a negative value.
func (p Policy) Delay(attempt int) time.Duration {
	if p.Base <= 0 {
		return 0
	}

	factor := p.Factor
	if factor < 1 {
		factor = 2
	}

	attempt = max(attempt, 0)
	d := float64(p.Base) * math.Pow(factor, float64(min(attempt, 62)))

	if p.Max > 0 && (d > float64(p.Max) || math.IsInf(d, 0)) {
		d = float64(p.Max)
	}

	if p.Jitter > 0 {
		j := min(p.Jitter, 1)

		r := rand.Float64() //nolint:gosec // jitter does not need crypto randomness
		if p.Rand != nil {
			r = p.Rand()
		}

		d *= 1 - j*r
	}

	// Converting a float64 beyond the int64 range is implementation-defined
	// (amd64 yields math.MinInt64, a negative delay; arm64 saturates).
	// float64(math.MaxInt64) rounds up to 2^63, itself out of range.
	if d >= float64(math.MaxInt64) || math.IsNaN(d) {
		return time.Duration(math.MaxInt64)
	}

	return time.Duration(d)
}
