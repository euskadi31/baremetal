package controller

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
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

func orgTarget(name string, gh GitHub, pools ...config.Pool) Target {
	return Target{
		Name:   name,
		Target: config.Target{URL: "https://github.com/" + name, Host: "github.com", Owner: name, Scope: config.ScopeOrganization},
		GitHub: gh, Pools: pools,
	}
}

// newTargetsHarness runs a controller serving two organizations, each with its
// own (fake) GitHub, through the same pool definition.
func newTargetsHarness(t *testing.T) (*harness, *fakeGH, *fakeGH) {
	t.Helper()

	ghA, ghB := newFakeGH(), newFakeGH()
	pool := testPool("linux", 10)

	h := newHarness(t, harnessOpts{noStart: true, mutate: func(c *Config) {
		c.Targets = []Target{orgTarget("org-a", ghA, pool), orgTarget("org-b", ghB, pool)}
	}})

	go func() { _ = h.c.Run(h.ctx); close(h.stopped) }()

	// Both organizations get a scale set with the same name (the same runs-on
	// label everywhere). The fakes even hand out the same scale set ID, so any
	// call routed to the wrong organization's client would show in the counts.
	if a, b := ghA.ssID(t, "linux"), ghB.ssID(t, "linux"); a != b {
		t.Fatalf("test assumption: fakes should allocate identical IDs (%d, %d)", a, b)
	}

	return h, ghA, ghB
}

func TestTargetsShareOneNodeWithoutOversubscribing(t *testing.T) {
	t.Parallel()

	h, ghA, ghB := newTargetsHarness(t)
	h.addNode("n1", 8, 64, 0) // 4 runners in total, whatever their organization

	la, lb := ghA.listener(t, ghA.ssID(t, "linux")), ghB.listener(t, ghB.ssID(t, "linux"))

	var wg sync.WaitGroup

	wg.Add(2)

	go func() { defer wg.Done(); la.deliver(github.Message{Initial: true, Stats: stats(10)}) }()
	go func() { defer wg.Done(); lb.deliver(github.Message{Initial: true, Stats: stats(10)}) }()

	wg.Wait()

	eventually(t, "node full", func() bool { return h.active() == 4 })

	la.deliver(github.Message{Stats: stats(10)})
	lb.deliver(github.Message{Stats: stats(10)})

	if h.active() != 4 {
		t.Fatalf("organizations oversubscribed the node: %d runners", h.active())
	}

	if used := h.ledgerUsed("n1"); used.CPU != resources.Cores(8) {
		t.Fatalf("used cpu %v", used.CPU)
	}

	eventually(t, "all runners ready", func() bool {
		return h.states("org-a/linux")[runner.Ready]+h.states("org-b/linux")[runner.Ready] == 4
	})

	a, b := h.states("org-a/linux"), h.states("org-b/linux")

	// Each runner's JIT configuration came from its own organization.
	if ghA.jits() != a[runner.Ready] || ghB.jits() != b[runner.Ready] {
		t.Fatalf("jit calls org-a=%d org-b=%d for runners %v / %v", ghA.jits(), ghB.jits(), a, b)
	}
}

// startRecorder records the pool ID of every start command sent through a link.
type startRecorder struct {
	fleet.Link

	mu    sync.Mutex
	pools []string
}

func (r *startRecorder) Send(ctx context.Context, cmd fleet.Command) error {
	if cmd.Start != nil {
		r.mu.Lock()
		r.pools = append(r.pools, cmd.Start.PoolID)
		r.mu.Unlock()
	}

	return r.Link.Send(ctx, cmd)
}

func (r *startRecorder) started() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.pools...)
}

func TestTargetsSendNodesThePoolName(t *testing.T) {
	t.Parallel()

	h, ghA, ghB := newTargetsHarness(t)

	rec := &startRecorder{}
	h.wrapLink = func(l fleet.Link) fleet.Link { rec.Link = l; return rec }
	h.addNode("n1", 8, 64, 0)

	ghA.listener(t, ghA.ssID(t, "linux")).deliver(github.Message{Initial: true, Stats: stats(1)})
	ghB.listener(t, ghB.ssID(t, "linux")).deliver(github.Message{Initial: true, Stats: stats(1)})

	eventually(t, "one runner per organization", func() bool {
		return h.states("org-a/linux")[runner.Ready] == 1 && h.states("org-b/linux")[runner.Ready] == 1
	})

	// A remote agent refuses a pool ID containing "/" (rpc.ValidateStart): the
	// controller's "<target>/<pool>" must not reach nodes, the pool name does.
	if got := rec.started(); len(got) != 2 || got[0] != "linux" || got[1] != "linux" {
		t.Fatalf("pool IDs sent to the node: %q", got)
	}
}

func TestTargetsShareCapacityFairly(t *testing.T) {
	t.Parallel()

	h, ghA, ghB := newTargetsHarness(t)
	la, lb := ghA.listener(t, ghA.ssID(t, "linux")), ghB.listener(t, ghB.ssID(t, "linux"))

	// Both organizations queue far more jobs than the fleet can run...
	la.deliver(github.Message{Initial: true, Stats: stats(10)})
	lb.deliver(github.Message{Initial: true, Stats: stats(10)})

	// ...then a node with room for 4 runners joins: it is split evenly, not
	// handed to whichever organization happens to be planned first.
	h.addNode("n1", 8, 64, 0)

	eventually(t, "node full", func() bool { return h.active() == 4 })

	if a, b := len(h.c.Status().Pools), h.active(); a != 2 || b != 4 {
		t.Fatalf("pools=%d active=%d", a, b)
	}

	h.c.mu.Lock()
	perPool := map[string]int{}
	for _, rs := range h.c.runners {
		perPool[rs.inst.PoolID]++
	}
	h.c.mu.Unlock()

	if perPool["org-a/linux"] != 2 || perPool["org-b/linux"] != 2 {
		t.Fatalf("unfair split: %v", perPool)
	}
}

func TestTargetsFreedCapacityGoesToWaitingOrganization(t *testing.T) {
	t.Parallel()

	h, ghA, ghB := newTargetsHarness(t)
	n1 := h.addNode("n1", 4, 64, 0) // 2 runners in total

	la, lb := ghA.listener(t, ghA.ssID(t, "linux")), ghB.listener(t, ghB.ssID(t, "linux"))

	// org-a takes the whole node first.
	la.deliver(github.Message{Initial: true, Stats: stats(2)})
	h.waitState("org-a/linux", runner.Ready, 2)

	// org-b's jobs queue: nothing left to place, nothing advertised.
	lb.deliver(github.Message{Initial: true, Stats: stats(1)})

	if got := h.states("org-b/linux"); len(got) != 0 {
		t.Fatalf("org-b got runners on a full node: %v", got)
	}

	if got := lb.max.Load(); got != 0 {
		t.Fatalf("org-b advertised %d, want 0 while the node is full", got)
	}

	// One org-a job runs and finishes.
	id := h.ids("org-a/linux", runner.Ready)[0]
	name := h.runnerName(id)

	h.gate(n1, id, "start")
	h.waitState("org-a/linux", runner.Running, 1)
	la.deliver(github.Message{Stats: stats(2), Started: []github.JobEvent{{RunnerName: name}}})
	h.gate(n1, id, "done")

	eventually(t, "org-a runner finalized", func() bool {
		h.c.mu.Lock()
		defer h.c.mu.Unlock()

		_, ok := h.c.runners[id]

		return !ok
	})

	la.deliver(github.Message{Stats: stats(1), Completed: []github.JobEvent{{RunnerName: name, Result: "succeeded"}}})

	// The freed slot goes to the organization that is waiting.
	h.c.Tick(h.ctx)
	h.waitState("org-b/linux", runner.Ready, 1)

	if ghB.jits() != 1 || ghA.jits() != 2 {
		t.Fatalf("jit calls org-a=%d org-b=%d, want 2/1", ghA.jits(), ghB.jits())
	}

	// The finished runner is deregistered from its own organization only.
	eventually(t, "org-a registration removed", func() bool { return len(ghA.removedIDs()) == 1 })

	if got := ghB.removedIDs(); len(got) != 0 {
		t.Fatalf("org-b was asked to remove org-a's runner: %v", got)
	}

	st := h.c.Status()
	if st.GitHubURL != "" || strings.Join(st.Targets, ",") != "org-a,org-b" || len(st.Pools) != 2 {
		t.Fatalf("status: %+v", st)
	}

	for _, p := range st.Pools {
		if p.RunsOn != "linux" || p.GitHubURL != "https://github.com/"+p.Target || p.Name != p.Target+"/linux" {
			t.Fatalf("pool status %+v", p)
		}
	}
}

// A single-target configuration converted to the targets list renames its
// pools ("linux" → "org-a/linux"). Runners still active from before must be
// adopted by the renamed pool, or they would be counted nowhere and their
// reservations rebuilt without resources.
func TestRestoreAdoptsRunnersOfRenamedPools(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.db")

	store, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, now := context.Background(), time.Now()
	_ = store.PutScaleSet(ctx, storage.ScaleSet{PoolID: "linux", ScaleSetID: 7, Name: "linux", Labels: []string{"linux"}, GitHubURL: "https://github.com/org-a", UpdatedAt: now})

	for _, inst := range []*runner.Instance{
		{ID: "rold", PoolID: "linux", NodeID: "n1", ReservationID: "res-rold", State: runner.Ready, CreatedAt: now, UpdatedAt: now, StateSince: now},
		{ID: "rgone", PoolID: "removed", NodeID: "n1", ReservationID: "res-rgone", State: runner.Ready, CreatedAt: now, UpdatedAt: now, StateSince: now},
	} {
		if err := store.PutRunner(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}

	_ = store.Close()

	pool := testPool("linux", 10)
	h := newHarness(t, harnessOpts{dbPath: dbPath, noStart: true, mutate: func(c *Config) {
		c.Targets = []Target{orgTarget("org-a", newFakeGH(), pool), orgTarget("org-b", newFakeGH(), pool)}
	}})

	if err := h.c.restore(ctx); err != nil {
		t.Fatal(err)
	}

	h.c.mu.Lock()
	adopted, unknown := h.c.runners["rold"].inst.PoolID, h.c.runners["rgone"].inst.PoolID
	h.c.mu.Unlock()

	if adopted != "org-a/linux" || unknown != "removed" {
		t.Fatalf("pools after restore: rold=%q rgone=%q", adopted, unknown)
	}

	persisted, _ := h.store.ListRunners(ctx, true)
	for _, r := range persisted {
		if r.ID == "rold" && r.PoolID != "org-a/linux" {
			t.Fatalf("adoption not persisted: %+v", r)
		}
	}
}

func TestTargetsConfigErrors(t *testing.T) {
	t.Parallel()

	p := testPool("linux", 1)

	if _, err := New(Config{Targets: []Target{orgTarget("a", newFakeGH(), p, p)}}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "duplicate pool") {
		t.Fatalf("duplicate pool in one target: %v", err)
	}

	if _, err := New(Config{Targets: []Target{orgTarget("a", nil, p)}}, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "no GitHub client") {
		t.Fatalf("missing client: %v", err)
	}

	c, err := New(Config{Targets: []Target{orgTarget("a", newFakeGH(), p), orgTarget("b", newFakeGH(), p)}}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if c.pools["a/linux"] == nil || c.pools["b/linux"] == nil || c.pools["a/linux"].ssName != "linux" {
		t.Fatalf("pools %v", c.pools)
	}

	// An unknown pool (configuration changed across a restart) is not deregistered anywhere.
	c.deregister(ghRunner{pool: "gone/linux", id: 7})
}

// Agents replay recent events after a reconnect. Terminal events of runners
// the controller already finalized must be ignored, while an event showing a
// live runner the controller does not know still stops it as an orphan.
func TestReplayedTerminalEventsDoNotStopAnything(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	sn := &scriptedNode{info: fleet.NodeInfo{ID: "s1", Name: "s1", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 500 * resources.GiB}}}
	pipe := fleet.NewPipe(sn)
	sn.pipe = pipe

	if err := h.c.AddNode(h.ctx, pipe); err != nil {
		t.Fatal(err)
	}

	stopsFor := func(id string) int {
		sn.mu.Lock()
		defer sn.mu.Unlock()

		n := 0

		for _, c := range sn.cmds {
			if c.Stop != nil && c.Stop.RunnerID == id {
				n++
			}
		}

		return n
	}

	for _, k := range []fleet.EventKind{fleet.EvExited, fleet.EvStartFailed, fleet.EvCleaned, fleet.EvCleanupFail} {
		pipe.Emit(fleet.Event{RunnerID: "gone", Kind: k})
	}

	pipe.Emit(fleet.Event{RunnerID: "orphan", Kind: fleet.EvReady})
	eventually(t, "live orphan stopped", func() bool { return stopsFor("orphan") == 1 })

	if n := stopsFor("gone"); n != 0 {
		t.Fatalf("a finished runner was stopped %d time(s) because of replayed events", n)
	}
}

// A node report can announce that a runner exited before the exit event
// arrives. That moves the runner to Stopping, but it was not a stop the
// controller asked for: a job that finished normally must stay "completed".
func TestReportBeforeExitEventKeepsCompletedOutcome(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})

	sn := &scriptedNode{info: fleet.NodeInfo{ID: "s1", Name: "s1", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 500 * resources.GiB}}}
	pipe := fleet.NewPipe(sn)
	sn.pipe = pipe

	if err := h.c.AddNode(h.ctx, pipe); err != nil {
		t.Fatal(err)
	}

	h.listener("pool-a").deliver(github.Message{Initial: true, Stats: stats(1)})

	cmd := sn.nextStart(t)
	for _, k := range []fleet.EventKind{fleet.EvPreparing, fleet.EvStarted, fleet.EvReady, fleet.EvRunning} {
		pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: k})
	}

	h.waitState("pool-a", runner.Running, 1)

	pipe.PushReport(fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: cmd.RunnerID, Phase: fleet.EvExited}}})
	h.waitState("pool-a", runner.Stopping, 1)

	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvExited, ExitCode: 0})
	pipe.Emit(fleet.Event{RunnerID: cmd.RunnerID, Kind: fleet.EvCleaned})

	eventually(t, "runner finalized", func() bool { return h.active() == 0 })

	r, err := h.store.GetRunner(context.Background(), cmd.RunnerID)
	if err != nil || r.Exec != runner.ExecCompleted {
		t.Fatalf("a job that exited on its own was classified %q (%v)", r.Exec, err)
	}
}

func TestWarnsWhenNodeCannotHostAnyRunner(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	c, err := New(Config{Pools: []config.Pool{testPool("pool-a", 2)}}, nil, newFakeGH(), nil, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}

	info := fleet.NodeInfo{Name: "small", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(3), Memory: 28 * resources.GiB}} // no disk left
	c.warnUnusableNode(info)

	if !strings.Contains(buf.String(), "cannot host a single runner") || !strings.Contains(buf.String(), "pool=pool-a") {
		t.Fatalf("expected a warning, got: %s", buf.String())
	}

	buf.Reset()
	info.Capacity.Disk = 100 * resources.GiB
	c.warnUnusableNode(info)

	info.OS = "darwin" // a node of another platform is not this pool's concern
	info.Capacity.Disk = 0
	c.warnUnusableNode(info)

	if buf.Len() != 0 {
		t.Fatalf("unexpected warning: %s", buf.String())
	}
}
