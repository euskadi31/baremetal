package backoff

import (
	"testing"
	"time"
)

func TestDelayGrowthAndCap(t *testing.T) {
	t.Parallel()

	p := Policy{Base: time.Second, Max: 10 * time.Second, Factor: 2}
	want := []time.Duration{1, 2, 4, 8, 10, 10, 10}

	for i, w := range want {
		if got := p.Delay(i); got != w*time.Second {
			t.Errorf("attempt %d: got %v want %v", i, got, w*time.Second)
		}
	}
}

func TestDelayJitterBounds(t *testing.T) {
	t.Parallel()

	for _, r := range []float64{0, 0.5, 0.999999} {
		p := Policy{Base: 10 * time.Second, Max: time.Minute, Factor: 2, Jitter: 0.5, Rand: func() float64 { return r }}
		d := p.Delay(0)

		if d > 10*time.Second || d < 5*time.Second {
			t.Errorf("rand=%v: delay %v outside [5s,10s]", r, d)
		}
	}

	// Real randomness stays in bounds too.
	p := Default()
	for range 200 {
		if d := p.Delay(3); d > p.Max || d <= 0 {
			t.Fatalf("delay %v out of bounds", d)
		}
	}
}

func TestDelayEdgeCases(t *testing.T) {
	t.Parallel()

	if (Policy{}).Delay(3) != 0 {
		t.Fatal("zero policy must not delay")
	}

	p := Policy{Base: time.Second, Max: time.Minute, Factor: 0.5} // invalid factor falls back to 2
	if p.Delay(2) != 4*time.Second {
		t.Fatalf("got %v", p.Delay(2))
	}

	if p.Delay(-5) != time.Second {
		t.Fatal("negative attempt must clamp to 0")
	}

	// Huge attempt counts must not overflow into negative durations.
	if d := (Policy{Base: time.Second, Factor: 2}).Delay(10_000); d < 0 {
		t.Fatalf("overflow: %v", d)
	}

	if d := (Policy{Base: time.Second, Max: time.Minute, Factor: 2, Jitter: 5, Rand: func() float64 { return 1 }}).Delay(0); d < 0 {
		t.Fatalf("jitter >1 must clamp, got %v", d)
	}
}
