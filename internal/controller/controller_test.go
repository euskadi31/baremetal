package controller

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
)

func (h *harness) ledgerUsed(node string) resources.Spec {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	return h.c.nodes[node].ledger.Snapshot().Used
}

func (h *harness) ledgerHas(node, resID string) bool {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	for _, r := range h.c.nodes[node].ledger.Snapshot().Reservations {
		if r.ID == resID {
			return true
		}
	}

	return false
}

func (h *harness) runnerName(id string) string {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	return h.c.runners[id].inst.RunnerName
}

var spec1 = resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 10 * resources.GiB}

func (h *harness) waitState(pool string, st runner.State, n int) {
	h.t.Helper()
	eventually(h.t, fmt.Sprintf("%d runner(s) in %s (have %v)", n, st, h.states(pool)), func() bool { return h.states(pool)[st] == n })
}

func TestScaleUpRunJobsAndRelease(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0) // fits 4 runners
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(3)})
	h.waitState("pool-a", runner.Ready, 3)

	if got := h.ledgerUsed("n1"); got != (resources.Spec{CPU: 3 * spec1.CPU, Memory: 3 * spec1.Memory, Disk: 3 * spec1.Disk}) {
		t.Fatalf("reserved %+v", got)
	}

	// Redelivered/duplicate statistics must not create more runners.
	l.deliver(github.Message{Stats: stats(3)})
	l.deliver(github.Message{Idle: true, Stats: stats(3)})
	h.waitState("pool-a", runner.Ready, 3)

	if h.gh.jits() != 3 {
		t.Fatalf("jit calls = %d, want 3", h.gh.jits())
	}

	// Run all three jobs concurrently on one host.
	ids := h.ids("pool-a", runner.Ready)
	started := make([]github.JobEvent, 0, 3)

	for _, id := range ids {
		h.gate(n1, id, "start")
		started = append(started, github.JobEvent{RunnerName: h.runnerName(id)})
	}

	h.waitState("pool-a", runner.Running, 3)
	l.deliver(github.Message{Stats: stats(3), Started: started})

	// Complete jobs one at a time: capacity is released and no replacement is created.
	for i, id := range ids {
		h.gate(n1, id, "done")
		name := h.runnerName(id)

		eventually(t, "runner finalized", func() bool {
			h.c.mu.Lock()
			defer h.c.mu.Unlock()
			_, ok := h.c.runners[id]

			return !ok
		})

		l.deliver(github.Message{Stats: stats(2 - i), Completed: []github.JobEvent{{RunnerName: name, Result: "succeeded"}}})
	}

	if h.active() != 0 {
		t.Fatalf("scale-to-zero failed: %d runners remain (%v)", h.active(), h.states("pool-a"))
	}

	if used := h.ledgerUsed("n1"); !used.IsZero() {
		t.Fatalf("resources not released: %+v", used)
	}

	if h.gh.jits() != 3 {
		t.Fatalf("extra runners were created after jobs completed: %d JIT calls", h.gh.jits())
	}

	eventually(t, "github registrations removed", func() bool { return len(h.gh.removedIDs()) == 3 })

	// Execution and cleanup are recorded separately, and persisted.
	all, _ := h.store.ListRunners(context.Background(), false)
	if len(all) != 3 {
		t.Fatalf("expected 3 persisted runners, got %d", len(all))
	}

	for _, r := range all {
		if r.State != runner.Finished || r.Exec != runner.ExecCompleted || r.Cleanup != runner.CleanupOK || r.ExitCode == nil || *r.ExitCode != 0 {
			t.Fatalf("bad final record: %+v", r)
		}
	}
}

func TestCapacityLimitsAndQueueing(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	h.addNode("n1", 4, 32, 0) // only 2 runners fit (4 cpu / 2)
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(5)})
	h.waitState("pool-a", runner.Ready, 2)

	// More demand than capacity: jobs stay queued, no oversubscription.
	l.deliver(github.Message{Stats: stats(5)})

	if h.active() != 2 || h.gh.jits() != 2 {
		t.Fatalf("active=%d jit=%d, want 2/2", h.active(), h.gh.jits())
	}

	if got := h.maxAdvertised("pool-a"); got != 2 {
		t.Fatalf("advertised capacity = %d, want 2 (what the fleet can host)", got)
	}
}

func TestNoNodesMeansZeroCapacity(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(4)})

	if h.active() != 0 || h.maxAdvertised("pool-a") != 0 || h.gh.jits() != 0 {
		t.Fatalf("active=%d max=%d jit=%d", h.active(), h.maxAdvertised("pool-a"), h.gh.jits())
	}

	// A node joining later immediately picks up queued work.
	h.addNode("late", 4, 32, 0)
	eventually(t, "late node starts runners", func() bool { return h.states("pool-a")[runner.Ready] == 2 })
}

// The node decides how many runners it accepts: heavy demand is bounded by the
// node's own max_runners, not by the pool.
func TestNodeMaxRunnersAndMinIdle(t *testing.T) {
	t.Parallel()

	p := testPool("pool-a")
	p.MinIdle = 1
	h := newHarness(t, harnessOpts{pools: []config.Pool{p}})
	h.addNode("n1", 16, 64, 3)
	l := h.listener("pool-a")

	// No demand: idle floor of 1.
	l.deliver(github.Message{Initial: true, Stats: stats(0)})
	h.waitState("pool-a", runner.Ready, 1)

	// Heavy demand: capped at the node's max_runners (its 16 CPUs would fit 8).
	l.deliver(github.Message{Stats: stats(50)})
	h.waitState("pool-a", runner.Ready, 3)

	if h.gh.jits() != 3 {
		t.Fatalf("jit=%d", h.gh.jits())
	}
}

func TestScaleDownOnlyIdleRunners(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0)
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(3)})
	h.waitState("pool-a", runner.Ready, 3)

	// One runner takes a job.
	busy := h.ids("pool-a", runner.Ready)[0]
	h.gate(n1, busy, "start")
	h.waitState("pool-a", runner.Running, 1)

	// Demand drops to 1 (the running job). Before the idle grace nothing is removed.
	l.deliver(github.Message{Stats: stats(1)})
	h.advance(10 * time.Second)
	l.deliver(github.Message{Stats: stats(1)})

	if got := h.states("pool-a")[runner.Ready]; got != 2 {
		t.Fatalf("idle runners removed before grace: %d ready", got)
	}

	// After the grace period the two idle runners are removed; the busy one is untouched.
	h.advance(2 * time.Minute)
	l.deliver(github.Message{Stats: stats(1)})

	eventually(t, "idle runners removed", func() bool { return h.active() == 1 })

	if st := h.states("pool-a"); st[runner.Running] != 1 {
		t.Fatalf("the executing job's runner must never be terminated by scale-down: %v", st)
	}
}

func TestProvisioningFailureBackoffNoInfiniteLoop(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	h.addNode("n1", 8, 32, 0)
	h.gh.mu.Lock()
	h.gh.jitErr = errors.New("github is down")
	h.gh.mu.Unlock()

	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(2)})

	eventually(t, "first failure", func() bool { return h.gh.jits() >= 1 })
	eventually(t, "failed runners finalized", func() bool { return h.active() == 0 })

	calls := h.gh.jits
	first := calls()

	// Hammering reconciliation inside the backoff window must not retry.
	for range 10 {
		l.deliver(github.Message{Stats: stats(2)})
	}

	if calls() != first {
		t.Fatalf("provisioning retried inside backoff window: %d → %d", first, calls())
	}

	// Reservations were released on failure.
	if used := h.ledgerUsed("n1"); !used.IsZero() {
		t.Fatalf("leaked reservation after failure: %+v", used)
	}

	// After the window passes and GitHub recovers, provisioning resumes.
	h.gh.mu.Lock()
	h.gh.jitErr = nil
	h.gh.mu.Unlock()
	h.advance(2 * time.Minute)
	l.deliver(github.Message{Stats: stats(2)})
	h.waitState("pool-a", runner.Ready, 2)
}

func TestFailingNodeIsAvoided(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	// "bad" sorts before "good", so tie-breaking prefers it until the breaker trips.
	bad := &scriptedNode{refuse: true, info: fleet.NodeInfo{ID: "bad", Name: "bad", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 500 * resources.GiB}}}
	bad.pipe = fleet.NewPipe(bad)

	if err := h.c.AddNode(h.ctx, bad.pipe); err != nil {
		t.Fatal(err)
	}

	h.addNode("good", 8, 32, 0)

	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(4)})

	// The bad node refuses its first start; afterwards everything lands on the good node.
	eventually(t, "4 runners ready on the good node", func() bool {
		l.deliver(github.Message{Stats: stats(4)})
		h.c.mu.Lock()
		defer h.c.mu.Unlock()

		ready := 0

		for _, rs := range h.c.runners {
			if rs.inst.State == runner.Ready && rs.inst.NodeID == "good" {
				ready++
			}
		}

		return ready == 4
	})

	// The first plan may place a couple of runners on the failing node at once;
	// after the breaker trips it must not be tried again.
	if n := bad.starts(); n > 2 {
		t.Fatalf("failing node should be avoided after its first failures, got %d attempts", n)
	}
}

func TestDrainStopsPlacementButKeepsJobs(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0)
	h.addNode("n2", 8, 32, 0)
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(2)})
	h.waitState("pool-a", runner.Ready, 2)

	// Run a job on n1 and drain n1.
	var onN1 string

	h.c.mu.Lock()
	for id, rs := range h.c.runners {
		if rs.inst.NodeID == "n1" {
			onN1 = id
		}
	}
	h.c.mu.Unlock()

	if onN1 != "" {
		h.gate(n1, onN1, "start")
		h.waitState("pool-a", runner.Running, 1)
	}

	if err := h.c.Drain(context.Background(), "n1", true); err != nil {
		t.Fatal(err)
	}

	// More demand: new runners go only to n2; the job on n1 keeps running.
	l.deliver(github.Message{Stats: stats(6)})
	eventually(t, "runners placed on n2 only", func() bool {
		h.c.mu.Lock()
		defer h.c.mu.Unlock()

		on1, on2 := 0, 0

		for _, rs := range h.c.runners {
			switch rs.inst.NodeID {
			case "n1":
				on1++
			case "n2":
				on2++
			}
		}

		return on2 == 4 && on1 <= 1
	})

	if onN1 != "" {
		if st := h.states("pool-a"); st[runner.Running] != 1 {
			t.Fatalf("drain interrupted a running job: %v", st)
		}
	}

	if err := h.c.Drain(context.Background(), "ghost", true); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("got %v", err)
	}
}

func TestNodeDisconnectStopsCapacityImmediately(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0)
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(2)})
	h.waitState("pool-a", runner.Ready, 2)

	if h.maxAdvertised("pool-a") < 2 {
		t.Fatal("expected capacity before disconnect")
	}

	n1.pipe.Close()

	eventually(t, "capacity drops to the runners that exist", func() bool { return h.maxAdvertised("pool-a") == 2 })

	// New demand cannot be placed on the disconnected node.
	l.deliver(github.Message{Stats: stats(6)})

	if h.active() != 2 || h.gh.jits() != 2 {
		t.Fatalf("work was scheduled on a disconnected node: active=%d jit=%d", h.active(), h.gh.jits())
	}

	// Existing runners still count (they may be mid-job), so no duplicates either.
	// After NodeLostAfter they are marked lost, freeing their slots for other nodes.
	h.advance(10 * time.Minute)
	h.c.Tick(context.Background())

	if st := h.states("pool-a"); st[runner.Lost] != 2 {
		t.Fatalf("runners should be lost after the node stays away: %v", st)
	}

	eventually(t, "registrations of lost runners removed", func() bool { return len(h.gh.removedIDs()) == 2 })
}

func TestTwoPoolsShareOneNodeWithoutOversubscribing(t *testing.T) {
	t.Parallel()

	pa, pb := testPool("pool-a"), testPool("pool-b")
	h := newHarness(t, harnessOpts{pools: []config.Pool{pa, pb}})
	h.addNode("n1", 8, 64, 0) // 4 runners total across both pools

	la, lb := h.listener("pool-a"), h.listener("pool-b")

	var wg sync.WaitGroup

	wg.Add(2)

	go func() { defer wg.Done(); la.deliver(github.Message{Initial: true, Stats: stats(10)}) }()
	go func() { defer wg.Done(); lb.deliver(github.Message{Initial: true, Stats: stats(10)}) }()

	wg.Wait()

	eventually(t, "node full", func() bool { return h.active() == 4 })

	// Settle, then verify the hard cap held.
	la.deliver(github.Message{Stats: stats(10)})
	lb.deliver(github.Message{Stats: stats(10)})

	if h.active() != 4 {
		t.Fatalf("pools oversubscribed the node: %d runners", h.active())
	}

	if used := h.ledgerUsed("n1"); used.CPU != resources.Cores(8) {
		t.Fatalf("used cpu %v", used.CPU)
	}
}

func TestRunnerCrashBeforeReadyFeedsBreakerAndIsCleaned(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0)
	n1.pipe.Close() // replace with a controllable link below

	// Wait until the controller has seen n1 go away, or the start could be
	// placed on the closed link (and n1 put in backoff) instead of on s1.
	eventually(t, "n1 disconnected", func() bool {
		h.c.mu.Lock()
		defer h.c.mu.Unlock()

		return !h.c.nodes["n1"].connected
	})

	// Drive events by hand through a scripted node.
	sn := &scriptedNode{info: fleet.NodeInfo{ID: "s1", Name: "s1", OS: "linux", Arch: "amd64", Executors: []string{"native"}, Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 500 * resources.GiB}}}
	pipe := fleet.NewPipe(sn)
	sn.pipe = pipe

	if err := h.c.AddNode(h.ctx, pipe); err != nil {
		t.Fatal(err)
	}

	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvPreparing})
	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvStarted})
	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvExited, ExitCode: 1})
	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvCleaned})

	eventually(t, "crashed runner finalized", func() bool { return h.active() == 0 })

	r, err := h.store.GetRunner(context.Background(), cmd.RunnerID)
	if err != nil || r.Exec != runner.ExecFailed || r.State != runner.Finished || r.Cleanup != runner.CleanupOK {
		t.Fatalf("%+v %v", r, err)
	}

	// The node is now in backoff for this pool: demand does not hammer it.
	l.deliver(github.Message{Stats: stats(1)})

	if sn.starts() != 1 {
		t.Fatalf("crash-looping node was retried inside the backoff window: %d starts", sn.starts())
	}

	failures, _ := h.store.RecentFailures(context.Background(), "pool-a", "s1", h.clk.Now().Add(-time.Hour))
	if failures != 1 {
		t.Fatalf("failed attempt not recorded: %d", failures)
	}
}

// scriptedNode lets a test play the node side by hand.
type scriptedNode struct {
	info fleet.NodeInfo
	pipe *fleet.Pipe
	mu   sync.Mutex
	cmds []fleet.Command
	// refuse makes Handle fail, simulating a broken node.
	refuse bool
}

func (s *scriptedNode) Info() fleet.NodeInfo { return s.info }
func (s *scriptedNode) Snapshot() fleet.Report {
	return fleet.Report{}
}

func (s *scriptedNode) Handle(_ context.Context, c fleet.Command) error {
	s.mu.Lock()
	s.cmds = append(s.cmds, c)
	s.mu.Unlock()

	if s.refuse {
		return errors.New("node refuses work")
	}

	return nil
}

func (s *scriptedNode) starts() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0

	for _, c := range s.cmds {
		if c.Start != nil {
			n++
		}
	}

	return n
}

func (s *scriptedNode) nextStart(t *testing.T) fleet.StartRunner {
	t.Helper()

	var out fleet.StartRunner

	eventually(t, "start command", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		for _, c := range s.cmds {
			if c.Start != nil {
				out = *c.Start

				return true
			}
		}

		return false
	})

	return out
}

func (s *scriptedNode) stops() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []string

	for _, c := range s.cmds {
		if c.Stop != nil {
			out = append(out, c.Stop.RunnerID)
		}
	}

	return out
}

func newScripted(t *testing.T, h *harness, id string) *scriptedNode {
	t.Helper()

	sn := &scriptedNode{info: fleet.NodeInfo{ID: id, Name: id, OS: "linux", Arch: "amd64", Executors: []string{"native"}, Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 500 * resources.GiB}}}
	sn.pipe = fleet.NewPipe(sn)

	if err := h.c.AddNode(h.ctx, sn.pipe); err != nil {
		t.Fatal(err)
	}

	return sn
}

func TestOrphanOnNodeIsStopped(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")

	sn.pipe.PushReport(fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: "rghost", Phase: fleet.EvRunning}}})
	eventually(t, "orphan stop sent", func() bool { return slices.Contains(sn.stops(), "rghost") })

	// An event for an untracked runner gets the same treatment.
	sn.pipe.Emit(fleet.Event{RunnerID: "rghost2", Kind: fleet.EvStarted})
	eventually(t, "orphan stop for event", func() bool { return slices.Contains(sn.stops(), "rghost2") })
}

func TestMissingRunnerInReportIsReconciled(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvReady})
	h.waitState("pool-a", runner.Ready, 1)

	// An empty report right away is tolerated (start commands may be in flight)...
	sn.pipe.PushReport(fleet.Report{})
	time.Sleep(50 * time.Millisecond)

	if h.active() != 1 {
		t.Fatal("runner reconciled away inside the missing-grace window")
	}

	// ...but once the grace passes, a runner the node no longer has is finalized and replaced.
	h.advance(time.Minute)
	sn.pipe.PushReport(fleet.Report{})

	eventually(t, "lost runner finalized", func() bool { return len(h.gh.removedIDs()) == 1 })

	r, _ := h.store.GetRunner(context.Background(), cmd.RunnerID)
	if r.State != runner.Finished || r.Exec != runner.ExecFailed {
		t.Fatalf("%+v", r)
	}
}

func TestStartTimeout(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvPreparing})
	eventually(t, "preparing", func() bool { return h.states("pool-a")[runner.Preparing] == 1 })

	h.advance(10 * time.Minute)
	h.c.Tick(context.Background())

	eventually(t, "stop sent after timeout", func() bool { return slices.Contains(sn.stops(), cmd.RunnerID) })

	r, _ := h.store.GetRunner(context.Background(), cmd.RunnerID)
	if r.Exec != runner.ExecTimeout {
		t.Fatalf("exec outcome %q", r.Exec)
	}
}

func TestCleanupFailureKeepsReservation(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvReady})
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvExited})
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvCleanupFail, Error: "device busy"})

	eventually(t, "cleanup_failed state", func() bool { return h.states("pool-a")[runner.CleanupFailed] == 1 })

	// A cleanup failure is never marked successful and keeps its resources reserved.
	if used := h.ledgerUsed("s1"); used.IsZero() {
		t.Fatal("reservation released although cleanup has not succeeded")
	}

	r, _ := h.store.GetRunner(context.Background(), cmd.RunnerID)
	if r.Cleanup != runner.CleanupError || r.Error != "device busy" {
		t.Fatalf("%+v", r)
	}

	// The node retries and succeeds: now it finishes and frees resources.
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvCleaned})
	eventually(t, "finished", func() bool {
		r, err := h.store.GetRunner(context.Background(), cmd.RunnerID)

		return err == nil && r.State == runner.Finished
	})

	// The old reservation is gone (a replacement runner for the still-assigned
	// job holds its own).
	if h.ledgerHas("s1", reservationID(cmd.RunnerID)) {
		t.Fatal("resources not released after successful retry")
	}

	if r, _ := h.store.GetRunner(context.Background(), cmd.RunnerID); r.Cleanup != runner.CleanupOK {
		t.Fatalf("%+v", r)
	}
}

func TestExitedRunnerJobStillCountedDoesNotSpawnReplacement(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	name := cmd.RunnerName

	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvReady})
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvRunning})
	// The job finishes and the runner exits before GitHub's next statistics message.
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvExited})
	sn.pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvCleaned})
	eventually(t, "runner gone", func() bool { return h.active() == 0 })

	// Stale statistics still say 1 assigned job. A replacement would be wasted.
	l.deliver(github.Message{Stats: stats(1)})

	if sn.starts() != 1 {
		t.Fatalf("a replacement runner was started for an already finished job (%d starts)", sn.starts())
	}

	// Once GitHub reports the completion, statistics are authoritative again.
	l.deliver(github.Message{Stats: stats(0), Completed: []github.JobEvent{{RunnerName: name, Result: "succeeded"}}})

	// New demand after the completion is served normally.
	l.deliver(github.Message{Stats: stats(1)})
	eventually(t, "new runner for new job", func() bool { return sn.starts() == 2 })
}

func TestRestartDoesNotDuplicateRunners(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	n1 := h.addNode("n1", 8, 32, 0)
	l := h.listener("pool-a")

	l.deliver(github.Message{Initial: true, Stats: stats(2)})
	h.waitState("pool-a", runner.Ready, 2)

	ids := h.ids("pool-a", runner.Ready)
	h.gate(n1, ids[0], "start")
	h.waitState("pool-a", runner.Running, 1)

	// "Crash" the controller: stop it and reopen the same database, keeping the node (as in
	// distributed mode, where agents keep supervising while the controller is down).
	h.cancel()
	<-h.stopped

	_ = h.store.Close()

	h2 := newHarnessWithNodes(t, h, n1)

	// The restored controller counts the runners that already exist.
	if h2.active() != 2 {
		t.Fatalf("restored %d runners, want 2", h2.active())
	}

	l2 := h2.listener("pool-a")
	l2.deliver(github.Message{Initial: true, Stats: stats(2)})
	time.Sleep(100 * time.Millisecond)

	if h2.gh.jits() != 0 {
		t.Fatalf("restart created duplicate runners: %d new JIT configs", h2.gh.jits())
	}

	if st := h2.states("pool-a"); st[runner.Running] != 1 || st[runner.Ready] != 1 {
		t.Fatalf("states after restart: %v", st)
	}

	// Reservations were rebuilt for the surviving runners.
	if used := h2.ledgerUsed("n1"); used.CPU != 2*spec1.CPU {
		t.Fatalf("reservations not restored: %+v", used)
	}
}

// newHarnessWithNodes starts a second controller over the same database and re-attaches
// the already-running node through a fresh link (as an agent reconnect would).
func newHarnessWithNodes(t *testing.T, old *harness, n *testNode) *harness {
	t.Helper()

	h2 := newHarness(t, harnessOpts{dbPath: old.dbPath, noStart: true})
	h2.root = old.root

	// New link over the same agent.
	pipe := fleet.NewPipe(n.a)
	n2 := &testNode{a: n.a, pipe: pipe, work: n.work}
	h2.nodes["n1"] = n2

	// The agent's emitter must now feed the new pipe.
	n.a.SetEmit(func(e fleet.Event) { pipe.Emit(e) })

	h2.start()

	if err := h2.c.AddNode(h2.ctx, pipe); err != nil {
		t.Fatal(err)
	}

	pipe.PushReport(n.a.Snapshot())

	return h2
}

func TestRestartFailsReservedRunnersAndRemovesRegistration(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dbPath := filepath.Join(root, "state.db")

	store, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	_ = store.PutRunner(context.Background(), &runner.Instance{ID: "rres", PoolID: "pool-a", NodeID: "n1", ReservationID: "res-rres", State: runner.Reserved, GitHubRunner: 4242, CreatedAt: now, UpdatedAt: now, StateSince: now})
	_ = store.Close()

	h := newHarness(t, harnessOpts{dbPath: dbPath})

	if h.active() != 0 {
		t.Fatalf("a never-started reserved runner must not survive a restart (%d active)", h.active())
	}

	eventually(t, "its registration is removed", func() bool { return slices.Contains(h.gh.removedIDs(), 4242) })
}

func TestStatusPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	h.addNode("n1", 8, 32, 0)
	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(1)})
	h.waitState("pool-a", runner.Ready, 1)

	h.c.Tick(context.Background())

	st := h.c.Status()
	if len(st.Pools) != 1 || st.Pools[0].Idle != 1 || st.Pools[0].AssignedJobs != 1 || st.Pools[0].RunsOn != "pool-a" || len(st.Nodes) != 1 || !st.Nodes[0].Connected || st.Nodes[0].Runners != 1 {
		t.Fatalf("%+v", st)
	}

	v, err := h.store.GetMeta(context.Background(), StatusMetaKey)
	if err != nil || v == "" {
		t.Fatalf("status not published: %v", err)
	}
}

func TestConcurrentBurstNeverOversubscribes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	h.addNode("n1", 8, 32, 0) // 4 fit
	l := h.listener("pool-a")
	l.deliver(github.Message{Initial: true, Stats: stats(0)})

	var wg sync.WaitGroup

	for range 20 {
		wg.Add(1)

		go func() {
			defer wg.Done()
			h.c.reconcilePool(h.ctx, h.c.pools["pool-a"])
		}()
	}

	h.c.mu.Lock()
	h.c.pools["pool-a"].stats = stats(100)
	h.c.mu.Unlock()

	for range 20 {
		wg.Add(1)

		go func() {
			defer wg.Done()
			h.c.reconcilePool(h.ctx, h.c.pools["pool-a"])
		}()
	}

	wg.Wait()
	eventually(t, "node filled exactly", func() bool { return h.active() == 4 })

	if used := h.ledgerUsed("n1"); used.CPU != resources.Cores(8) {
		t.Fatalf("used %+v", used)
	}

	// Reservations are counted first; JIT configurations are generated
	// asynchronously right after.
	eventually(t, "4 JIT configurations", func() bool { return h.gh.jits() >= 4 })
	time.Sleep(100 * time.Millisecond)

	if h.gh.jits() != 4 {
		t.Fatalf("jit calls %d, want exactly 4", h.gh.jits())
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()

	if _, err := New(Config{}, nil, nil, nil, nil); err == nil {
		t.Fatal("pools required")
	}
}

func TestAddNodeValidation(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{noStart: true})
	bad := &scriptedNode{info: fleet.NodeInfo{ID: "../x", OS: "linux", Arch: "amd64"}}

	if err := h.c.AddNode(context.Background(), fleet.NewPipe(bad)); err == nil {
		t.Fatal("invalid node id must be rejected")
	}
}
