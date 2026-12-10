package resources

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

var one = Spec{CPU: Cores(1), Memory: GiB, Disk: 10 * GiB}

func TestLedgerReserveLimits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     LedgerConfig
		reqs    []Spec
		wantOK  int
		wantErr error
	}{
		{"cpu bound", LedgerConfig{Capacity: Spec{Cores(2), 100 * GiB, 100 * GiB}}, []Spec{one, one, one}, 2, ErrInsufficient},
		{"memory bound", LedgerConfig{Capacity: Spec{Cores(8), 2 * GiB, 100 * GiB}}, []Spec{one, one, one}, 2, ErrInsufficient},
		{"disk bound", LedgerConfig{Capacity: Spec{Cores(8), 8 * GiB, 20 * GiB}}, []Spec{one, one, one}, 2, ErrInsufficient},
		{"slot bound", LedgerConfig{Capacity: Spec{Cores(8), 8 * GiB, 800 * GiB}, MaxRunners: 1}, []Spec{one, one}, 1, ErrNoSlot},
		{"overcommit cpu", LedgerConfig{Capacity: Spec{Cores(2), 8 * GiB, 800 * GiB}, CPUOvercommit: 2}, []Spec{one, one, one, one, one}, 4, ErrInsufficient},
		{"overcommit <=1 ignored", LedgerConfig{Capacity: Spec{Cores(2), 8 * GiB, 800 * GiB}, CPUOvercommit: 0.5}, []Spec{one, one, one}, 2, ErrInsufficient},
		{"overcommit never touches memory", LedgerConfig{Capacity: Spec{Cores(2), 1 * GiB, 800 * GiB}, CPUOvercommit: 4}, []Spec{one, one}, 1, ErrInsufficient},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			l := NewLedger(tt.cfg)
			ok := 0

			var last error

			for i, r := range tt.reqs {
				if _, err := l.Reserve(fmt.Sprint(i), "o", "p", r, 0); err != nil {
					last = err
				} else {
					ok++
				}
			}

			if ok != tt.wantOK || !errors.Is(last, tt.wantErr) {
				t.Fatalf("ok=%d err=%v", ok, last)
			}
		})
	}
}

func TestLedgerLifecycle(t *testing.T) {
	t.Parallel()

	clk := newClock()
	l := NewLedger(LedgerConfig{Capacity: Spec{Cores(2), 4 * GiB, 40 * GiB}, Clock: clk})

	r, err := l.Reserve("a", "runner-a", "pool", one, time.Minute)
	if err != nil || r.State != Held || r.Expires.IsZero() {
		t.Fatalf("%+v %v", r, err)
	}

	if _, err := l.Reserve("a", "x", "p", one, time.Minute); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("want duplicate, got %v", err)
	}

	// Not expired yet.
	if got := l.Expire(); len(got) != 0 {
		t.Fatalf("expired early: %v", got)
	}

	clk.Advance(2 * time.Minute)

	if got := l.Expire(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("expire = %v", got)
	}

	if s := l.Snapshot(); !s.Used.IsZero() {
		t.Fatalf("expired reservation still counted: %+v", s.Used)
	}

	// Confirm prevents expiry and is idempotent.
	if _, err := l.Reserve("b", "runner-b", "pool", one, time.Minute); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := l.Confirm("b"); err != nil {
			t.Fatal(err)
		}
	}

	clk.Advance(time.Hour)

	if got := l.Expire(); len(got) != 0 {
		t.Fatalf("active reservation expired: %v", got)
	}

	if err := l.Confirm("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	if !l.Release("b") || l.Release("b") {
		t.Fatal("release should free once and be idempotent")
	}
}

func TestLedgerDrainingAndRestore(t *testing.T) {
	t.Parallel()

	l := NewLedger(LedgerConfig{Capacity: Spec{Cores(2), 4 * GiB, 40 * GiB}})
	if err := l.Restore(Reservation{ID: "r1", Owner: "o", Spec: one}); err != nil {
		t.Fatal(err)
	}

	if err := l.Restore(Reservation{ID: "r1", Spec: one}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("got %v", err)
	}

	if err := l.Restore(Reservation{ID: "r2", Spec: Spec{Cores(9), 0, 0}}); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("got %v", err)
	}

	l.SetDraining(true)

	if _, err := l.Reserve("n", "o", "p", one, 0); !errors.Is(err, ErrDraining) {
		t.Fatalf("got %v", err)
	}

	s := l.Snapshot()
	if !s.Draining || len(s.Reservations) != 1 {
		t.Fatalf("drain must keep existing reservations: %+v", s)
	}
}

func TestSnapshotSlots(t *testing.T) {
	t.Parallel()

	l := NewLedger(LedgerConfig{Capacity: Spec{Cores(8), 8 * GiB, 80 * GiB}, MaxRunners: 3})
	_, _ = l.Reserve("a", "o", "p", one, 0)

	s := l.Snapshot()
	if s.FreeSlots != 2 || s.Free.CPU != Cores(7) {
		t.Fatalf("%+v", s)
	}
}

// Many goroutines race for a node that fits exactly N runners; exactly N
// must win, never more.
func TestLedgerNoDoubleAllocation(t *testing.T) {
	t.Parallel()

	const fits, contenders = 5, 200

	l := NewLedger(LedgerConfig{Capacity: Spec{Cores(fits), fits * GiB, fits * 10 * GiB}})

	var won atomic.Int32

	var wg sync.WaitGroup

	for i := range contenders {
		wg.Add(1)

		go func() {
			defer wg.Done()

			if _, err := l.Reserve(fmt.Sprint("r", i), "o", "p", one, 0); err == nil {
				won.Add(1)
			}
		}()
	}

	wg.Wait()

	if got := won.Load(); got != fits {
		t.Fatalf("won=%d want %d", got, fits)
	}

	if s := l.Snapshot(); s.Free.CPU != 0 || s.Free.Memory != 0 {
		t.Fatalf("free should be exactly zero: %+v", s.Free)
	}
}

func FuzzLedgerInvariant(f *testing.F) {
	f.Add([]byte{1, 2, 3, 200, 9})

	f.Fuzz(func(t *testing.T, ops []byte) {
		capacity := Spec{Cores(4), 4 * GiB, 40 * GiB}
		l := NewLedger(LedgerConfig{Capacity: capacity})

		for i, op := range ops {
			id := fmt.Sprint(op % 8)

			switch op % 3 {
			case 0, 1:
				_, _ = l.Reserve(id, "o", "p", Spec{MilliCPU(op) * 10, Bytes(op) * MiB, Bytes(op) * GiB / 8}, 0)
			default:
				l.Release(id)
			}

			s := l.Snapshot()
			if !capacity.Fits(s.Used) {
				t.Fatalf("step %d: oversubscribed: used=%+v", i, s.Used)
			}
		}
	})
}

func TestLedgerSetDisk(t *testing.T) {
	t.Parallel()

	l := NewLedger(LedgerConfig{Capacity: Spec{CPU: 4000, Memory: 8 * GiB, Disk: 20 * GiB}})
	if _, err := l.Reserve("a", "r1", "p", Spec{CPU: 1000, Memory: GiB, Disk: 8 * GiB}, 0); err != nil {
		t.Fatal(err)
	}

	if prev := l.SetDisk(10 * GiB); prev != 20*GiB {
		t.Fatalf("previous disk = %s", prev)
	}

	// The existing reservation stays; a new one no longer fits.
	if _, err := l.Reserve("b", "r2", "p", Spec{CPU: 1000, Memory: GiB, Disk: 8 * GiB}, 0); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("want ErrInsufficient, got %v", err)
	}

	if s := l.Snapshot(); len(s.Reservations) != 1 || s.Capacity.Disk != 10*GiB || s.Free.Disk != 2*GiB {
		t.Fatalf("%+v", s)
	}

	l.SetDisk(-GiB)

	if got := l.Snapshot().Capacity.Disk; got != 0 {
		t.Fatalf("negative disk kept: %s", got)
	}
}
