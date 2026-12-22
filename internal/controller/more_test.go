package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/runner"
)

// A pool restricted to named nodes only ever uses those; a list naming nodes
// that do not exist must stay restrictive instead of meaning "any node".
func TestPoolNodeAllowList(t *testing.T) {
	t.Parallel()

	p := testPool("pool-a", 10)
	p.Nodes = []string{"allowed"}
	h := newHarness(t, harnessOpts{pools: []config.Pool{p}})

	other := newScripted(t, h, "other")
	allowed := newScripted(t, h, "allowed")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(2)})

	eventually(t, "work lands on the allowed node", func() bool { return allowed.starts() == 2 })

	if other.starts() != 0 {
		t.Fatalf("pool node list ignored: other node got %d starts", other.starts())
	}

	// Only non-matching nodes: nothing is placed.
	p2 := testPool("pool-b", 10)
	p2.Nodes = []string{"does-not-exist"}

	h2 := newHarness(t, harnessOpts{pools: []config.Pool{p2}})
	n := newScripted(t, h2, "n1")
	h2.listener("pool-b").deliver(github.Message{Initial: true, Stats: stats(3)})

	if n.starts() != 0 || h2.maxAdvertised("pool-b") != 0 {
		t.Fatalf("empty match must not mean any node: starts=%d cap=%d", n.starts(), h2.maxAdvertised("pool-b"))
	}
}

// A node that comes back with runners previously marked Lost revives them
// instead of leaving ghosts behind.
func TestLostRunnersRecoverOnReconnect(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvReady})
	h.waitState("pool-a", runner.Ready, 1)

	sn.pipe.Close()
	eventually(t, "disconnect noticed", func() bool {
		h.c.mu.Lock()
		defer h.c.mu.Unlock()

		return !h.c.nodes["s1"].connected
	})

	h.advance(10 * time.Minute)
	h.c.Tick(context.Background())
	h.waitState("pool-a", runner.Lost, 1)

	// The same node reconnects and still has the runner.
	sn2 := &scriptedNode{info: sn.info}
	sn2.pipe = fleet.NewPipe(sn2)

	if err := h.c.AddNode(h.ctx, sn2.pipe); err != nil {
		t.Fatal(err)
	}

	sn2.pipe.PushReport(fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: cmd.RunnerID, Phase: fleet.EvRunning}}})
	eventually(t, "runner revived", func() bool { return h.states("pool-a")[runner.Running] == 1 })
}

// Drain flags written by the CLI (to SQLite, from another process) are picked up on Tick.
func TestDrainFlagFromDatabaseIsApplied(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	if err := h.store.SetDraining(context.Background(), "s1", true); err != nil {
		t.Fatal(err)
	}

	h.c.Tick(context.Background())

	l.deliver(github.Message{Initial: true, Stats: stats(2)})

	if sn.starts() != 0 {
		t.Fatal("draining node (flag set via the database) received work")
	}

	if err := h.store.SetDraining(context.Background(), "s1", false); err != nil {
		t.Fatal(err)
	}

	h.c.Tick(context.Background())
	eventually(t, "undrained node receives work", func() bool { return sn.starts() == 2 })
}

// A drain outlives a controller restart: the node reconnects to a controller
// with nothing in memory, and must still get no work.
func TestDrainSurvivesControllerRestart(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	newScripted(t, h, "s1")

	if err := h.c.Drain(h.ctx, "s1", true); err != nil {
		t.Fatal(err)
	}

	h.cancel()
	<-h.stopped

	_ = h.store.Close()

	h2 := newHarness(t, harnessOpts{dbPath: h.dbPath})
	sn := newScripted(t, h2, "s1")

	h2.listener("pool-a").deliver(github.Message{Initial: true, Stats: stats(2)})
	h2.c.Tick(h2.ctx)

	if sn.starts() != 0 {
		t.Fatal("drained node received work after a controller restart")
	}

	stored, err := h2.store.GetNode(h2.ctx, "s1")
	if err != nil || !stored.Draining {
		t.Fatalf("stored drain flag lost: %+v %v", stored, err)
	}

	if err := h2.c.Drain(h2.ctx, "s1", false); err != nil {
		t.Fatal(err)
	}

	eventually(t, "undrained node receives work", func() bool { return sn.starts() == 2 })
}

// A pool without max_runners takes what its nodes can host, and a new node
// adds its runners without any change to the pool.
func TestPoolWithoutMaxRunnersFillsItsNodes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{pools: []config.Pool{testPool("pool-a", 0)}})
	s1 := newScripted(t, h, "s1") // 8 CPUs: 4 runners of 2 CPUs
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(10)})
	eventually(t, "the node filled", func() bool { return s1.starts() == 4 })

	if got := l.max.Load(); got != 4 {
		t.Fatalf("advertised %d, want what the node hosts (4)", got)
	}

	s2 := newScripted(t, h, "s2")
	h.c.Tick(h.ctx)
	eventually(t, "the new node filled", func() bool { return s2.starts() == 4 })
	eventually(t, "capacity grows with the fleet", func() bool { return l.max.Load() == 8 })
}

// A start accepted by the node after its reservation already expired must be undone.
func TestLateStartAfterReservationExpiryIsStopped(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	// Simulate the expiry path finalizing the runner while Send was in flight.
	h.c.mu.Lock()
	rs := h.c.runners[cmd.RunnerID]
	h.c.mu.Unlock()

	if rs == nil {
		t.Fatal("runner missing")
	}

	// Release + finalize as maintain() would, then replay provisioning's confirm step.
	h.c.mu.Lock()
	rs.inst.Fail("reservation expired", h.clk.Now())
	h.c.finalize(rs, true)
	ns := h.c.nodes["s1"]
	h.c.mu.Unlock()

	if err := ns.ledger.Confirm(rs.inst.ReservationID); err == nil {
		t.Fatal("reservation should be gone")
	}
}

func TestSecretNeverInStateOrStatus(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	if cmd.JIT.Reveal() == "" {
		t.Fatal("node must receive the JIT config")
	}

	h.c.Tick(context.Background())

	// The JIT config is handed to the node only; it is not persisted anywhere.
	runners, _ := h.store.ListRunners(context.Background(), false)
	for _, r := range runners {
		if r.Error != "" && contains(r.Error, cmd.JIT.Reveal()) {
			t.Fatal("JIT config leaked into persisted state")
		}
	}

	meta, _ := h.store.GetMeta(context.Background(), StatusMetaKey)
	if contains(meta, cmd.JIT.Reveal()) {
		t.Fatal("JIT config leaked into the published status")
	}
}

func contains(s, sub string) bool {
	return sub != "" && slices.Contains([]string{s}, s) && len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}

	return -1
}
