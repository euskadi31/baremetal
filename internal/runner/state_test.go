package runner

import (
	"errors"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

var allStates = []State{Pending, Reserved, Preparing, Starting, Ready, Running, Stopping, Cleaning, Finished, Failed, CleanupFailed, Lost}

func TestHappyPath(t *testing.T) {
	t.Parallel()

	i := &Instance{ID: "r1", State: Pending}
	path := []State{Reserved, Preparing, Starting, Ready, Running, Stopping, Cleaning, Finished}

	for k, s := range path {
		now := t0.Add(time.Duration(k) * time.Second)
		if err := i.Transition(s, now); err != nil {
			t.Fatalf("%s: %v", s, err)
		}

		if i.State != s || !i.StateSince.Equal(now) {
			t.Fatalf("state/since not updated: %+v", i)
		}
	}

	if !i.State.Terminal() {
		t.Fatal("finished must be terminal")
	}
}

func TestInvalidTransitions(t *testing.T) {
	t.Parallel()

	bad := []struct{ from, to State }{
		{Pending, Running}, {Pending, Finished}, {Ready, Pending}, {Running, Ready},
		{Running, Starting}, {Finished, Pending}, {Finished, Cleaning}, {Cleaning, Running},
		{CleanupFailed, Finished}, {Stopping, Running}, {Reserved, Ready},
	}

	for _, b := range bad {
		i := &Instance{ID: "x", State: b.from}
		if err := i.Transition(b.to, t0); !errors.Is(err, ErrInvalidTransition) {
			t.Errorf("%s→%s should be rejected, got %v", b.from, b.to, err)
		}

		if i.State != b.from {
			t.Errorf("rejected transition mutated state to %s", i.State)
		}
	}
}

// Every non-terminal state must be able to reach Finished, otherwise an
// instance could get stuck forever holding resources.
func TestEveryStateCanFinish(t *testing.T) {
	t.Parallel()

	for _, s := range allStates {
		if s == Pending {
			continue // pending never held resources; it is dropped, not cleaned
		}

		if !reaches(s, Finished) {
			t.Errorf("%s cannot reach finished", s)
		}
	}
}

func reaches(from, to State) bool {
	seen := map[State]bool{}

	var walk func(State) bool

	walk = func(s State) bool {
		if s == to {
			return true
		}

		if seen[s] {
			return false
		}

		seen[s] = true

		for _, n := range transitions[s] {
			if walk(n) {
				return true
			}
		}

		return false
	}

	return walk(from)
}

func TestFail(t *testing.T) {
	t.Parallel()

	i := &Instance{State: Starting}
	i.Fail("boom", t0)

	if i.State != Failed || i.Error != "boom" {
		t.Fatalf("%+v", i)
	}

	// Cleaning cannot go to Failed: the error is recorded, state kept.
	c := &Instance{State: Cleaning}
	c.Fail("rm failed", t0)

	if c.State != Cleaning || c.Error != "rm failed" {
		t.Fatalf("%+v", c)
	}
}

func TestNeedsCleanup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		s    State
		c    CleanupOutcome
		want bool
	}{
		{Pending, CleanupPending, false},
		{Reserved, CleanupPending, true},
		{Running, CleanupPending, true},
		{Failed, CleanupPending, true},
		{CleanupFailed, CleanupError, true},
		{Cleaning, CleanupError, true},
		{Cleaning, CleanupOK, false},
		{Finished, CleanupOK, false},
		{Finished, CleanupPending, false},
	}

	for _, tt := range tests {
		i := &Instance{State: tt.s, Cleanup: tt.c}
		if got := i.NeedsCleanup(); got != tt.want {
			t.Errorf("%s/%q: got %v want %v", tt.s, tt.c, got, tt.want)
		}
	}
}

func TestSafeToRemoveIdle(t *testing.T) {
	t.Parallel()

	i := &Instance{State: Ready, StateSince: t0}

	if i.SafeToRemoveIdle(t0.Add(30*time.Second), time.Minute) {
		t.Fatal("removed before grace")
	}

	if !i.SafeToRemoveIdle(t0.Add(time.Minute), time.Minute) {
		t.Fatal("should be removable after grace")
	}

	i.State = Running
	if i.SafeToRemoveIdle(t0.Add(time.Hour), time.Minute) {
		t.Fatal("a running job must never be removed by scale-down")
	}
}

func TestStateHelpers(t *testing.T) {
	t.Parallel()

	if Pending.Active() || Finished.Active() || !Running.Active() || !CleanupFailed.Active() {
		t.Fatal("Active wrong")
	}

	if !Ready.Idle() || Running.Idle() {
		t.Fatal("Idle wrong")
	}

	if CanTransition("bogus", Ready) {
		t.Fatal("unknown state must not transition")
	}
}

// Invariant: arbitrary transition sequences never leave the instance in a
// state outside the known set, and rejected transitions never mutate it.
func FuzzTransitions(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})

	f.Fuzz(func(t *testing.T, seq []byte) {
		known := map[State]bool{}
		for _, s := range allStates {
			known[s] = true
		}

		i := &Instance{State: Pending}

		for _, b := range seq {
			to := allStates[int(b)%len(allStates)]
			before := i.State

			if err := i.Transition(to, t0); err != nil && i.State != before {
				t.Fatalf("rejected transition mutated state %s→%s", before, i.State)
			}

			if !known[i.State] {
				t.Fatalf("unknown state %q", i.State)
			}

			if before == Finished && i.State != Finished {
				t.Fatalf("left terminal state")
			}
		}
	})
}
