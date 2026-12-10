package resources

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Reservation errors.
var (
	ErrInsufficient = errors.New("insufficient resources")
	ErrNoSlot       = errors.New("no free runner slot")
	ErrDuplicate    = errors.New("reservation already exists")
	ErrNotFound     = errors.New("reservation not found")
	ErrDraining     = errors.New("node is draining")
)

// ReservationState is the lifecycle of a reservation.
type ReservationState string

// Reservation states. A Held reservation expires unless confirmed; an Active
// reservation lives until it is explicitly released.
const (
	Held   ReservationState = "held"
	Active ReservationState = "active"
)

// Reservation is a claim on node resources owned by one runner instance.
type Reservation struct {
	ID      string           `json:"id"`
	Owner   string           `json:"owner"` // runner instance ID
	PoolID  string           `json:"pool_id"`
	Spec    Spec             `json:"spec"`
	State   ReservationState `json:"state"`
	Expires time.Time        `json:"expires,omitzero"` // zero once Active
}

// Clock abstracts time for deterministic tests.
type Clock interface{ Now() time.Time }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// SystemClock returns a Clock backed by time.Now.
func SystemClock() Clock { return realClock{} }

// LedgerConfig configures a Ledger.
type LedgerConfig struct {
	// Capacity is what the node offers to runners (host total minus reserves).
	Capacity Spec
	// MaxRunners caps concurrent reservations. Zero means unlimited by slots.
	MaxRunners int
	// CPUOvercommit scales the CPU capacity. 1 (or 0) means no overcommit.
	// Memory and disk are never overcommitted.
	CPUOvercommit float64
	Clock         Clock
}

// Ledger is a concurrency-safe set of reservations against a fixed capacity.
// All checks and mutations happen under one mutex and perform no I/O, so two
// concurrent Reserve calls can never claim the same resources.
type Ledger struct {
	mu       sync.Mutex
	capacity Spec
	slots    int
	clock    Clock
	draining bool
	items    map[string]Reservation
}

// NewLedger builds a Ledger.
func NewLedger(cfg LedgerConfig) *Ledger {
	capacity := cfg.Capacity
	if cfg.CPUOvercommit > 1 {
		capacity = capacity.ScaleCPU(cfg.CPUOvercommit)
	}

	clk := cfg.Clock
	if clk == nil {
		clk = SystemClock()
	}

	return &Ledger{capacity: capacity, slots: cfg.MaxRunners, clock: clk, items: map[string]Reservation{}}
}

func (l *Ledger) usedLocked() Spec {
	var used Spec
	for _, r := range l.items {
		used = used.Add(r.Spec)
	}

	return used
}

// Reserve atomically claims spec for owner. The reservation is Held until
// Confirm is called or ttl elapses (see Expire). A non-positive ttl creates
// the reservation directly in the Active state.
func (l *Ledger) Reserve(id, owner, poolID string, spec Spec, ttl time.Duration) (Reservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.draining {
		return Reservation{}, ErrDraining
	}

	if _, ok := l.items[id]; ok {
		return Reservation{}, fmt.Errorf("%w: %s", ErrDuplicate, id)
	}

	if l.slots > 0 && len(l.items) >= l.slots {
		return Reservation{}, ErrNoSlot
	}

	free := l.capacity.Sub(l.usedLocked())
	if !free.Fits(spec) {
		return Reservation{}, fmt.Errorf("%w: need %s, free %s", ErrInsufficient, spec.Human(), free.Human())
	}

	r := Reservation{ID: id, Owner: owner, PoolID: poolID, Spec: spec, State: Active}
	if ttl > 0 {
		r.State = Held
		r.Expires = l.clock.Now().Add(ttl)
	}

	l.items[id] = r

	return r, nil
}

// Restore re-inserts an Active reservation recovered from persistent state.
// It bypasses the draining flag but still refuses to oversubscribe.
func (l *Ledger) Restore(r Reservation) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if _, ok := l.items[r.ID]; ok {
		return fmt.Errorf("%w: %s", ErrDuplicate, r.ID)
	}

	if !l.capacity.Sub(l.usedLocked()).Fits(r.Spec) {
		return fmt.Errorf("%w: restoring %s", ErrInsufficient, r.ID)
	}

	r.State = Active
	r.Expires = time.Time{}
	l.items[r.ID] = r

	return nil
}

// Confirm promotes a Held reservation to Active. It is idempotent.
func (l *Ledger) Confirm(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	r, ok := l.items[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}

	r.State = Active
	r.Expires = time.Time{}
	l.items[id] = r

	return nil
}

// Release frees a reservation. Releasing an unknown ID is a no-op so cleanup
// can be retried safely; the return value reports whether anything was freed.
func (l *Ledger) Release(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	_, ok := l.items[id]
	delete(l.items, id)

	return ok
}

// Expire releases Held reservations whose deadline has passed and returns
// their IDs in sorted order.
func (l *Ledger) Expire() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.clock.Now()

	var out []string

	for id, r := range l.items {
		if r.State == Held && !r.Expires.After(now) {
			delete(l.items, id)

			out = append(out, id)
		}
	}

	sort.Strings(out)

	return out
}

// SetDraining toggles draining. A draining ledger rejects new reservations
// but keeps existing ones.
func (l *Ledger) SetDraining(v bool) {
	l.mu.Lock()
	l.draining = v
	l.mu.Unlock()
}

// SetDisk replaces the disk capacity and returns the previous one. Disk is
// the only capacity that changes while a node runs: other workloads on the
// machine fill and free its volume. Existing reservations are kept even if
// they no longer fit; only new ones see the smaller capacity.
func (l *Ledger) SetDisk(d Bytes) Bytes {
	l.mu.Lock()
	defer l.mu.Unlock()

	prev := l.capacity.Disk
	l.capacity.Disk = max(d, 0)

	return prev
}

// Snapshot is a point-in-time view of a Ledger.
type Snapshot struct {
	Capacity     Spec
	Used         Spec
	Free         Spec
	Slots        int // 0 = unlimited
	FreeSlots    int // meaningful only when Slots > 0
	Reservations []Reservation
	Draining     bool
}

// Snapshot returns a consistent copy of the ledger state.
func (l *Ledger) Snapshot() Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()

	used := l.usedLocked()
	s := Snapshot{
		Capacity: l.capacity, Used: used, Free: l.capacity.Sub(used),
		Slots: l.slots, Draining: l.draining,
	}

	if l.slots > 0 {
		s.FreeSlots = max(l.slots-len(l.items), 0)
	}

	for _, r := range l.items {
		s.Reservations = append(s.Reservations, r)
	}

	sort.Slice(s.Reservations, func(i, j int) bool { return s.Reservations[i].ID < s.Reservations[j].ID })

	return s
}
