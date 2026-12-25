package controller

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
	"github.com/euskadi31/baremetal/internal/testutil"
)

// ---- fake GitHub (narrow adapter boundary) ----

type fakeGH struct {
	mu        sync.Mutex
	nextSS    int
	ssByName  map[string]int
	jitCalls  int
	jitErr    error
	removed   []int64
	listeners map[string]*fakeListener
	nextRun   int64
}

func newFakeGH() *fakeGH {
	return &fakeGH{ssByName: map[string]int{}, listeners: map[string]*fakeListener{}, nextSS: 100, nextRun: 1000}
}

func (f *fakeGH) EnsureScaleSet(_ context.Context, name string, labels []string) (github.ScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id, ok := f.ssByName[name]
	if !ok {
		f.nextSS++
		id = f.nextSS
		f.ssByName[name] = id
	}

	return github.ScaleSet{ID: id, Name: name, Labels: labels}, nil
}

func (f *fakeGH) NewJIT(_ context.Context, _ int, name string) (github.JIT, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.jitCalls++

	if f.jitErr != nil {
		return github.JIT{}, f.jitErr
	}

	f.nextRun++

	return github.JIT{RunnerID: f.nextRun, RunnerName: name, Config: executor.Secret("JIT-" + name)}, nil
}

func (f *fakeGH) RemoveRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	f.removed = append(f.removed, id)
	f.mu.Unlock()

	return nil
}

func (f *fakeGH) NewListener(cfg github.ListenConfig) Listener {
	f.mu.Lock()
	defer f.mu.Unlock()

	l := &fakeListener{msgs: make(chan msgReq, 16), ready: make(chan struct{})}
	l.max.Store(int64(cfg.MaxRunners))
	f.listeners[fmt.Sprint(cfg.ScaleSetID)] = l

	return l
}

func (f *fakeGH) listener(t *testing.T, ssID int) *fakeListener {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		f.mu.Lock()
		l := f.listeners[fmt.Sprint(ssID)]
		f.mu.Unlock()

		if l != nil {
			<-l.ready

			return l
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("no listener for scale set %d", ssID)

	return nil
}

func (f *fakeGH) removedIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]int64(nil), f.removed...)
}

type msgReq struct {
	m    github.Message
	done chan struct{}
}

type fakeListener struct {
	msgs  chan msgReq
	ready chan struct{}
	max   atomicInt64
	once  sync.Once
}

type atomicInt64 struct {
	mu sync.Mutex
	v  int64
}

func (a *atomicInt64) Store(v int64) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicInt64) Load() int64   { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

func (l *fakeListener) SetMaxRunners(n int) { l.max.Store(int64(n)) }

func (l *fakeListener) Run(ctx context.Context, h github.Handler) error {
	l.once.Do(func() { close(l.ready) })

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r := <-l.msgs:
			_ = h.Handle(ctx, r.m) // sequential, like the real listener
			close(r.done)
		}
	}
}

// deliver sends a message through the listener goroutine and waits for it to be handled.
func (l *fakeListener) deliver(m github.Message) {
	r := msgReq{m: m, done: make(chan struct{})}
	l.msgs <- r
	<-r.done
}

func stats(assigned int) github.Stats { return github.Stats{TotalAssignedJobs: assigned} }

// ---- fake clock ----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- harness ----

type harness struct {
	t       *testing.T
	ctx     context.Context
	cancel  context.CancelFunc
	c       *Controller
	gh      *fakeGH
	store   *storage.Store
	clk     *fakeClock
	root    string
	dbPath  string
	nodes   map[string]*testNode
	stopped chan struct{}
	// wrapLink, when set, wraps the link of the next nodes added (to observe
	// what the controller sends them).
	wrapLink func(fleet.Link) fleet.Link
}

type testNode struct {
	a    *agent.Agent
	pipe *fleet.Pipe
	work string
}

// testPool is a small Linux pool. How many of its runners start is up to the
// nodes (their resources and max_runners), as in production.
func testPool(name string) config.Pool {
	return config.Pool{
		Name: name, OS: "linux", Arch: "amd64", Executor: "native", Labels: []string{name},
		Runner: resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 10 * resources.GiB},
	}
}

type harnessOpts struct {
	pools   []config.Pool
	mutate  func(*Config)
	dbPath  string
	noStart bool
}

func newHarness(t *testing.T, o harnessOpts) *harness {
	t.Helper()

	root := t.TempDir()

	if o.dbPath == "" {
		o.dbPath = filepath.Join(root, "state.db")
	}

	if len(o.pools) == 0 {
		o.pools = []config.Pool{testPool("pool-a")}
	}

	store, err := storage.Open(context.Background(), o.dbPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	clk := newClock()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := Config{
		Target: config.Target{URL: "https://github.com/o/r", Owner: "o", Repo: "r", Scope: config.ScopeRepository},
		Pools:  o.pools, Version: "test",
		Runner:         config.RunnerConfig{Version: "v0.0.0", IdleGrace: config.Duration(time.Minute)},
		TickInterval:   time.Hour, // tests drive Tick manually
		FailureBackoff: backoff.Policy{Base: time.Minute, Max: 10 * time.Minute, Factor: 2},
	}
	if o.mutate != nil {
		o.mutate(&cfg)
	}

	gh := newFakeGH()

	c, err := New(cfg, store, gh, clk, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	h := &harness{t: t, ctx: ctx, cancel: cancel, c: c, gh: gh, store: store, clk: clk, root: root, dbPath: o.dbPath, nodes: map[string]*testNode{}, stopped: make(chan struct{})}

	if !o.noStart {
		h.start()
	}

	return h
}

// start runs the controller in the background and waits for scale sets.
func (h *harness) start() {
	go func() { _ = h.c.Run(h.ctx); close(h.stopped) }()

	for _, p := range h.c.cfg.Pools {
		h.gh.listener(h.t, h.ssID(p.Name))
	}
}

func (h *harness) ssID(pool string) int { return h.gh.ssID(h.t, pool) }

// ssID waits for the scale set named name to be registered on f.
func (f *fakeGH) ssID(t *testing.T, name string) int {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		f.mu.Lock()
		id, ok := f.ssByName[name]
		f.mu.Unlock()

		if ok {
			return id
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("scale set %s never registered", name)

	return 0
}

func (f *fakeGH) jits() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.jitCalls
}

// addNode creates a real agent (fake runner process) on the harness controller.
func (h *harness) addNode(id string, cpus int, memGiB int, maxRunners int) *testNode {
	h.t.Helper()

	work := filepath.Join(h.root, "work-"+id)
	host := append(os.Environ(), "FAKE_RUNNER_MODE=gate")

	a, pipe, err := agent.NewLocal(h.ctx, agent.Config{
		NodeID: id, Name: id, WorkRoot: work,
		Host:       resources.Host{OS: "linux", Arch: "amd64", CPUs: cpus + 1, Memory: resources.Bytes(memGiB+1) * resources.GiB, DiskFree: 1000 * resources.GiB},
		Reserve:    resources.Reserve{CPU: resources.Cores(1), Memory: resources.GiB, Disk: 0},
		MaxRunners: maxRunners,
		Executors: map[string]executor.Executor{"native": native.New(native.Options{
			WorkRoot: work, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"},
		})},
		Dist:           stubDist{dir: testutil.FakeRunnerDir(h.t)},
		StopGrace:      2 * time.Second,
		DiskFree:       func(string) (resources.Bytes, error) { return 1000 * resources.GiB, nil },
		CleanupBackoff: backoff.Policy{Base: time.Millisecond, Max: 5 * time.Millisecond, Factor: 2},
	}, 0)
	if err != nil {
		h.t.Fatal(err)
	}

	var link fleet.Link = pipe
	if h.wrapLink != nil {
		link = h.wrapLink(pipe)
	}

	if err := h.c.AddNode(h.ctx, link); err != nil {
		h.t.Fatal(err)
	}

	n := &testNode{a: a, pipe: pipe, work: work}
	h.nodes[id] = n

	// Runner processes outlive the controller context; make sure none leak
	// past the test (registered after the TempDir cleanup, so it runs first).
	h.t.Cleanup(func() {
		// Stop the controller first, or it would keep replacing the runners
		// we are shutting down.
		h.cancel()

		select {
		case <-h.stopped:
		case <-time.After(30 * time.Second):
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_ = a.Shutdown(ctx)
		a.Wait()
	})

	return n
}

type stubDist struct{ dir string }

func (s stubDist) Ensure(context.Context, string, string, string) (*runner.Distribution, error) {
	return &runner.Distribution{Tag: "v0.0.0", Dir: s.dir}, nil
}

// pool listener for a pool.
func (h *harness) listener(pool string) *fakeListener { return h.gh.listener(h.t, h.ssID(pool)) }

// states returns runner states for the pool from the controller's records.
func (h *harness) states(pool string) map[runner.State]int {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	out := map[runner.State]int{}

	for _, rs := range h.c.runners {
		if rs.inst.PoolID == pool {
			out[rs.inst.State]++
		}
	}

	return out
}

func (h *harness) ids(pool string, state runner.State) []string {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	var out []string

	for id, rs := range h.c.runners {
		if rs.inst.PoolID == pool && rs.inst.State == state {
			out = append(out, id)
		}
	}

	return out
}

func (h *harness) active() int {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	return len(h.c.runners)
}

// eventually polls cond with a generous bound (event-driven, no fixed sleeps in assertions).
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for: %s", what)
}

func (h *harness) gate(node *testNode, runnerID, name string) {
	h.t.Helper()

	if err := os.WriteFile(filepath.Join(node.work, runnerID, name), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// advance moves the fake clock and simulates the heartbeats that connected
// nodes would have sent meanwhile (otherwise they would look stale).
func (h *harness) advance(d time.Duration) {
	h.clk.Advance(d)

	h.c.mu.Lock()
	defer h.c.mu.Unlock()

	for _, ns := range h.c.nodes {
		if ns.connected {
			ns.lastSeen = h.clk.Now()
		}
	}
}

func (h *harness) maxAdvertised(pool string) int64 { return h.listener(pool).max.Load() }
