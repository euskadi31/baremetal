// Package scheduler decides how many runners a pool needs and where to place
// them. It is pure: no I/O, no clocks, no global state. Given identical
// inputs it returns identical decisions, which makes it easy to test and to
// reason about under concurrency. Actual resource claims are made atomically
// by the resources.Ledger of the chosen node; the scheduler only proposes.
package scheduler

import (
	"slices"
	"sort"

	"github.com/euskadi31/baremetal/internal/resources"
)

// Strategy selects among eligible nodes.
type Strategy string

// Placement strategies.
const (
	// LeastLoaded spreads runners: it picks the node with the most headroom
	// left after placement. This is the default for multi-node fleets.
	LeastLoaded Strategy = "least-loaded"
	// BestFit packs runners: it picks the node with the least headroom left
	// after placement, keeping other nodes free for larger runners.
	BestFit Strategy = "best-fit"
)

// Node is the scheduler's view of one machine.
type Node struct {
	ID        string
	OS, Arch  string
	Executors []string
	Labels    map[string]string
	Healthy   bool
	Draining  bool
	Capacity  resources.Spec // offerable capacity (after host reserves)
	Free      resources.Spec // capacity minus active reservations
	// FreeSlots is the number of additional runners the node's own cap allows;
	// a negative value means no cap.
	FreeSlots int
}

// Pool is the scheduler's view of one scale-set pool.
type Pool struct {
	ID       string
	OS, Arch string
	Executor string
	Runner   resources.Spec
	MinIdle  int
	// Max caps the pool's runners. 0 means no pool ceiling: as many as the
	// eligible nodes can host (each node bounds itself with its reserve and
	// max_runners), never more than AutoMax.
	Max      int
	Nodes    []string // eligible node IDs; empty = any
	Selector map[string]string
}

// AutoMax bounds a pool without a ceiling (Max 0): a safety net, far above
// what a fleet of machines hosts.
const AutoMax = 1000

// ceiling is the pool's runner cap: Max, or AutoMax without one.
func (p Pool) ceiling() int {
	if p.Max > 0 {
		return p.Max
	}

	return AutoMax
}

// Reason explains why a node is not eligible for a pool.
type Reason string

// Ineligibility reasons.
const (
	Eligible        Reason = ""
	NotHealthy      Reason = "node is offline"
	IsDraining      Reason = "node is draining"
	WrongPlatform   Reason = "os/arch mismatch"
	NoExecutor      Reason = "executor unavailable on node"
	NotListed       Reason = "node not in pool node list"
	SelectorMissing Reason = "node labels do not match selector"
	NoSlot          Reason = "node runner limit reached"
	NoCapacity      Reason = "insufficient free resources"
)

// Check reports whether n can host one more runner of pool p, and why not.
func Check(n Node, p Pool) Reason {
	switch {
	case !n.Healthy:
		return NotHealthy
	case n.Draining:
		return IsDraining
	case n.OS != p.OS || n.Arch != p.Arch:
		return WrongPlatform
	case !slices.Contains(n.Executors, p.Executor):
		return NoExecutor
	case len(p.Nodes) > 0 && !slices.Contains(p.Nodes, n.ID):
		return NotListed
	case !labelsMatch(n.Labels, p.Selector):
		return SelectorMissing
	case n.FreeSlots == 0:
		return NoSlot
	case !n.Free.Fits(p.Runner):
		return NoCapacity
	}

	return Eligible
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}

	return true
}

// Placement is one scheduling decision.
type Placement struct {
	NodeID string
}

// Place picks a node for a single runner, or reports false when none fits.
func Place(nodes []Node, p Pool, s Strategy) (string, bool) {
	best := ""
	bestScore := 0.0
	found := false

	for _, n := range nodes {
		if Check(n, p) != Eligible {
			continue
		}

		score := headroom(n, p.Runner)
		if s == BestFit {
			score = -score
		}

		// Higher score wins; ties break on node ID for determinism.
		if !found || score > bestScore || (score == bestScore && n.ID < best) {
			best, bestScore, found = n.ID, score, true
		}
	}

	return best, found
}

// headroom is the mean fraction of capacity still free on n after placing r.
func headroom(n Node, r resources.Spec) float64 {
	after := n.Free.Sub(r)

	frac := func(free, total int64) float64 {
		if total <= 0 {
			return 0
		}

		return float64(free) / float64(total)
	}

	return (frac(int64(after.CPU), int64(n.Capacity.CPU)) +
		frac(int64(after.Memory), int64(n.Capacity.Memory)) +
		frac(int64(after.Disk), int64(n.Capacity.Disk))) / 3
}

// Plan places up to count runners, accounting for the resources consumed by
// earlier placements in the same plan so a burst never targets the same free
// space twice. It works on a private copy of nodes.
func Plan(nodes []Node, p Pool, count int, s Strategy) []Placement {
	work := slices.Clone(nodes)
	out := make([]Placement, 0, min(max(count, 0), 16))

	for range count {
		id, ok := Place(work, p, s)
		if !ok {
			break
		}

		out = append(out, Placement{NodeID: id})

		for i := range work {
			if work[i].ID == id {
				work[i].Free = work[i].Free.Sub(p.Runner)
				if work[i].FreeSlots > 0 {
					work[i].FreeSlots--
				}

				break
			}
		}
	}

	return out
}

// Desired is the number of runners the pool should have: the authoritative
// GitHub demand signal (statistics.TotalAssignedJobs) plus the configured
// idle floor, capped at the pool maximum. Job lifecycle messages are
// deliberately not used to derive demand. Without a pool maximum, placement
// is what bounds it: runners are only started where they fit.
func Desired(p Pool, totalAssignedJobs int) int {
	return min(p.ceiling(), max(totalAssignedJobs, 0)+p.MinIdle)
}

// Runner is the scheduler's view of an existing runner instance.
type Runner struct {
	ID     string
	Idle   bool // registered and not executing a job, safe-to-stop candidate
	NodeID string
	// Age orders scale-down candidates; larger = older.
	Age int64
}

// ScaleUp returns how many new runners to request given current non-finished
// runners (starting, ready or running).
func ScaleUp(p Pool, totalAssignedJobs, current int) int {
	return max(Desired(p, totalAssignedJobs)-current, 0)
}

// ScaleDown returns the IDs of runners that may be stopped because the pool
// holds more runners than needed. Only idle runners are ever returned, so an
// executing job is never terminated by a capacity decrease. Oldest idle
// runners go first; ties break on ID.
func ScaleDown(p Pool, totalAssignedJobs int, current []Runner) []string {
	excess := len(current) - Desired(p, totalAssignedJobs)
	if excess <= 0 {
		return nil
	}

	idle := make([]Runner, 0, len(current))
	for _, r := range current {
		if r.Idle {
			idle = append(idle, r)
		}
	}

	sort.Slice(idle, func(i, j int) bool {
		if idle[i].Age != idle[j].Age {
			return idle[i].Age > idle[j].Age
		}

		return idle[i].ID < idle[j].ID
	})

	n := min(excess, len(idle))
	out := make([]string, 0, n)

	for _, r := range idle[:n] {
		out = append(out, r.ID)
	}

	return out
}

// Capacity is the maximum number of runners to advertise to GitHub for the
// pool: runners that already exist plus the additional runners the fleet can
// actually host right now, capped by the pool maximum when there is one. An
// offline node contributes nothing because it is never Healthy in the input.
func Capacity(nodes []Node, p Pool, current int, s Strategy) int {
	extra := len(Plan(nodes, p, max(p.ceiling()-current, 0), s))

	return min(p.ceiling(), current+extra)
}
