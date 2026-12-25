package scheduler

import (
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"testing"

	"github.com/euskadi31/baremetal/internal/resources"
)

var runner1 = resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 20 * resources.GiB}

func node(id string, cpus int, memGiB int) Node {
	c := resources.Spec{CPU: resources.Cores(cpus), Memory: resources.Bytes(memGiB) * resources.GiB, Disk: 500 * resources.GiB}

	return Node{ID: id, OS: "linux", Arch: "amd64", Executors: []string{"native"}, Healthy: true, Capacity: c, Free: c, FreeSlots: -1}
}

func pool() Pool {
	return Pool{ID: "p", OS: "linux", Arch: "amd64", Executor: "native", Runner: runner1}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		edit func(n *Node, p *Pool)
		want Reason
	}{
		{"eligible", func(*Node, *Pool) {}, Eligible},
		{"offline", func(n *Node, _ *Pool) { n.Healthy = false }, NotHealthy},
		{"draining", func(n *Node, _ *Pool) { n.Draining = true }, IsDraining},
		{"wrong os", func(n *Node, _ *Pool) { n.OS = "darwin" }, WrongPlatform},
		{"wrong arch", func(n *Node, _ *Pool) { n.Arch = "arm64" }, WrongPlatform},
		{"no executor", func(_ *Node, p *Pool) { p.Executor = "container" }, NoExecutor},
		{"not listed", func(_ *Node, p *Pool) { p.Nodes = []string{"other"} }, NotListed},
		{"listed", func(_ *Node, p *Pool) { p.Nodes = []string{"n"} }, Eligible},
		{"selector miss", func(_ *Node, p *Pool) { p.Selector = map[string]string{"gpu": "yes"} }, SelectorMissing},
		{"selector hit", func(n *Node, p *Pool) {
			n.Labels = map[string]string{"gpu": "yes"}
			p.Selector = map[string]string{"gpu": "yes"}
		}, Eligible},
		{"no slot", func(n *Node, _ *Pool) { n.FreeSlots = 0 }, NoSlot},
		{"one slot", func(n *Node, _ *Pool) { n.FreeSlots = 1 }, Eligible},
		{"cpu short", func(n *Node, _ *Pool) { n.Free.CPU = 1000 }, NoCapacity},
		{"mem short", func(n *Node, _ *Pool) { n.Free.Memory = resources.GiB }, NoCapacity},
		{"disk short", func(n *Node, _ *Pool) { n.Free.Disk = resources.GiB }, NoCapacity},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			n, p := node("n", 8, 16), pool()
			tt.edit(&n, &p)

			if got := Check(n, p); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestPlaceStrategies(t *testing.T) {
	t.Parallel()

	big, small := node("big", 16, 64), node("small", 4, 8)
	small.Free = resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 100 * resources.GiB} // tight

	if id, ok := Place([]Node{small, big}, pool(), LeastLoaded); !ok || id != "big" {
		t.Fatalf("least-loaded picked %q", id)
	}

	if id, ok := Place([]Node{big, small}, pool(), BestFit); !ok || id != "small" {
		t.Fatalf("best-fit picked %q", id)
	}

	if _, ok := Place(nil, pool(), LeastLoaded); ok {
		t.Fatal("no nodes should not place")
	}
}

func TestPlaceDeterministicTieBreak(t *testing.T) {
	t.Parallel()

	a, b := node("a", 8, 16), node("b", 8, 16)

	for _, order := range [][]Node{{a, b}, {b, a}} {
		if id, _ := Place(order, pool(), LeastLoaded); id != "a" {
			t.Fatalf("tie must break on ID, got %s", id)
		}
	}
}

func TestPlanDoesNotDoubleAllocate(t *testing.T) {
	t.Parallel()

	// 8 CPUs / 2 per runner = 4 runners; request 10.
	n := node("n", 8, 64)
	plan := Plan([]Node{n}, pool(), 10, LeastLoaded)

	if len(plan) != 4 {
		t.Fatalf("planned %d runners, node fits 4", len(plan))
	}

	// Input must not be mutated.
	if n.Free != n.Capacity {
		t.Fatal("Plan mutated its input")
	}
}

func TestPlanRespectsFreeSlots(t *testing.T) {
	t.Parallel()

	n := node("n", 64, 256)
	n.FreeSlots = 2

	if got := len(Plan([]Node{n}, pool(), 5, LeastLoaded)); got != 2 {
		t.Fatalf("got %d want 2", got)
	}
}

func TestPlanSpreadsAcrossNodes(t *testing.T) {
	t.Parallel()

	plan := Plan([]Node{node("a", 8, 16), node("b", 8, 16)}, pool(), 4, LeastLoaded)
	count := map[string]int{}

	for _, p := range plan {
		count[p.NodeID]++
	}

	if count["a"] != 2 || count["b"] != 2 {
		t.Fatalf("expected an even spread, got %v", count)
	}
}

func TestPlanZeroAndNegative(t *testing.T) {
	t.Parallel()

	if len(Plan([]Node{node("a", 8, 16)}, pool(), 0, LeastLoaded)) != 0 || len(Plan([]Node{node("a", 8, 16)}, pool(), -3, LeastLoaded)) != 0 {
		t.Fatal("non-positive counts must plan nothing")
	}
}

func TestDesiredAndScaleUp(t *testing.T) {
	t.Parallel()

	p := pool()
	p.MinIdle = 1

	tests := []struct{ assigned, current, wantDesired, wantUp int }{
		{0, 0, 1, 1},    // idle floor
		{0, 1, 1, 0},    // already at floor
		{3, 0, 4, 4},    // demand + floor
		{3, 4, 4, 0},    // converged
		{10, 0, 11, 11}, // no pool cap: placement bounds it
		{10, 5, 11, 6},
		{-4, 0, 1, 1}, // defensive against bad input
		{2, 7, 3, 0},  // never negative
	}

	for _, tt := range tests {
		if got := Desired(p, tt.assigned); got != tt.wantDesired {
			t.Errorf("Desired(%d)=%d want %d", tt.assigned, got, tt.wantDesired)
		}

		if got := ScaleUp(p, tt.assigned, tt.current); got != tt.wantUp {
			t.Errorf("ScaleUp(%d,%d)=%d want %d", tt.assigned, tt.current, got, tt.wantUp)
		}
	}
}

func TestScaleToZero(t *testing.T) {
	t.Parallel()

	p := pool() // MinIdle 0

	if Desired(p, 0) != 0 || ScaleUp(p, 0, 0) != 0 {
		t.Fatal("scale-to-zero: no demand must mean no runners")
	}
}

func TestScaleDownOnlyIdle(t *testing.T) {
	t.Parallel()

	p := pool()
	rs := []Runner{
		{ID: "busy1", Idle: false, Age: 100},
		{ID: "idleNew", Idle: true, Age: 1},
		{ID: "idleOld", Idle: true, Age: 50},
		{ID: "busy2", Idle: false, Age: 90},
	}

	// Demand 1 → want 1 runner, have 4 → excess 3, but only 2 are idle.
	got := ScaleDown(p, 1, rs)
	if !slices.Equal(got, []string{"idleOld", "idleNew"}) {
		t.Fatalf("got %v", got)
	}

	if got := ScaleDown(p, 4, rs); got != nil {
		t.Fatalf("no excess, got %v", got)
	}

	// Never returns a busy runner even if everything is excess.
	for _, id := range ScaleDown(p, 0, rs) {
		if id == "busy1" || id == "busy2" {
			t.Fatalf("scale-down selected an active job runner %s", id)
		}
	}
}

func TestScaleDownTieBreak(t *testing.T) {
	t.Parallel()

	got := ScaleDown(pool(), 0, []Runner{{ID: "b", Idle: true, Age: 5}, {ID: "a", Idle: true, Age: 5}})
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("got %v", got)
	}
}

func TestCapacity(t *testing.T) {
	t.Parallel()

	p := pool()

	n := node("n", 8, 64) // fits 4

	if got := Capacity([]Node{n}, p, 0, LeastLoaded); got != 4 {
		t.Fatalf("got %d want 4", got)
	}

	// With 2 existing runners the node's Free already excludes them (2 more fit),
	// and we advertise existing+extra.
	n.Free = resources.Spec{CPU: resources.Cores(4), Memory: 56 * resources.GiB, Disk: 400 * resources.GiB}
	if got := Capacity([]Node{n}, p, 2, LeastLoaded); got != 4 {
		t.Fatalf("got %d want 4", got)
	}

	// An offline node stops contributing immediately.
	n.Healthy = false
	if got := Capacity([]Node{n}, p, 2, LeastLoaded); got != 2 {
		t.Fatalf("offline node must not add capacity, got %d", got)
	}

	// The node decides: its own max_runners (free slots) caps what it takes,
	// however much room it has.
	big := node("n", 64, 256)
	big.FreeSlots = 3
	if got := Capacity([]Node{big}, p, 0, LeastLoaded); got != 3 {
		t.Fatalf("got %d want 3", got)
	}

	if got := Capacity(nil, p, 0, LeastLoaded); got != 0 {
		t.Fatalf("no nodes → 0, got %d", got)
	}
}

// The nodes decide: demand is not capped by the pool, and the pool
// advertises what every eligible node accepts.
func TestNodesDecidePoolSize(t *testing.T) {
	t.Parallel()

	p := pool()
	p.MinIdle = 1

	if got := Desired(p, 30); got != 31 {
		t.Fatalf("Desired=%d want 31", got)
	}

	if got := Desired(p, 5*AutoMax); got != AutoMax {
		t.Fatalf("Desired=%d want the AutoMax safety net", got)
	}

	nodes := []Node{node("a", 8, 64), node("b", 8, 64)} // 4 fit on each
	if got := Capacity(nodes, p, 0, LeastLoaded); got != 8 {
		t.Fatalf("Capacity=%d want 8", got)
	}

	// Adding a node adds its runners, with no change to the pool.
	nodes = append(nodes, node("c", 4, 64))
	if got := Capacity(nodes, p, 0, LeastLoaded); got != 10 {
		t.Fatalf("Capacity=%d want 10", got)
	}

	if got := Capacity(nil, p, 3, LeastLoaded); got != 3 {
		t.Fatalf("existing runners still count: %d", got)
	}
}

// Competing pools on one node: each plan is computed against the same
// snapshot, but ledger reservation (tested in resources) is what arbitrates.
// Here we assert that concurrent use of the pure functions is race free.
func TestConcurrentPlanning(t *testing.T) {
	t.Parallel()

	nodes := []Node{node("a", 8, 16), node("b", 16, 32)}

	var wg sync.WaitGroup

	for range 50 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			if got := len(Plan(nodes, pool(), 3, LeastLoaded)); got != 3 {
				t.Errorf("got %d", got)
			}
		}()
	}

	wg.Wait()
}

// Property: for random fleets and pools, a plan never exceeds any node's
// capacity, and is identical across repeated invocations.
func TestPlanInvariantsRandomized(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(1))

	for iter := range 300 {
		var nodes []Node

		for i := range rng.Intn(5) + 1 {
			n := node(fmt.Sprintf("n%d", i), rng.Intn(16)+1, rng.Intn(64)+1)
			n.Healthy = rng.Intn(5) != 0

			if rng.Intn(3) == 0 {
				n.FreeSlots = rng.Intn(4)
			}

			nodes = append(nodes, n)
		}

		p := pool()
		p.Runner.CPU = resources.MilliCPU(rng.Intn(4000) + 500)
		p.Runner.Memory = resources.Bytes(rng.Intn(8)+1) * resources.GiB

		strategy := LeastLoaded
		if iter%2 == 0 {
			strategy = BestFit
		}

		plan := Plan(nodes, p, rng.Intn(30), strategy)
		if again := Plan(nodes, p, len(plan), strategy); !slices.Equal(plan, again) && len(plan) > 0 {
			t.Fatalf("non-deterministic plan: %v vs %v", plan, again)
		}

		used := map[string]resources.Spec{}
		slots := map[string]int{}

		for _, pl := range plan {
			used[pl.NodeID] = used[pl.NodeID].Add(p.Runner)
			slots[pl.NodeID]++
		}

		for _, n := range nodes {
			if !n.Free.Fits(used[n.ID]) {
				t.Fatalf("iter %d: node %s oversubscribed: used %+v free %+v", iter, n.ID, used[n.ID], n.Free)
			}

			if n.FreeSlots >= 0 && slots[n.ID] > n.FreeSlots {
				t.Fatalf("iter %d: node %s exceeded slots", iter, n.ID)
			}

			if slots[n.ID] > 0 && !n.Healthy {
				t.Fatalf("iter %d: placed on offline node", iter)
			}
		}
	}
}

func FuzzDesired(f *testing.F) {
	f.Add(0, 0, 0)
	f.Add(5, 2, 3)

	f.Fuzz(func(t *testing.T, assigned, minIdle, current int) {
		if minIdle < 0 || minIdle > AutoMax {
			return
		}

		p := Pool{MinIdle: minIdle}

		d := Desired(p, assigned)
		if d < 0 || d > AutoMax {
			t.Fatalf("desired %d outside [0,%d]", d, AutoMax)
		}

		if up := ScaleUp(p, assigned, current); up < 0 {
			t.Fatalf("negative scale-up %d", up)
		}
	})
}
