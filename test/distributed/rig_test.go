package distributed

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/rpc"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
	"github.com/euskadi31/baremetal/internal/testutil"
	"github.com/euskadi31/baremetal/test/fakegithub"
)

func testLogger() *slog.Logger {
	if os.Getenv("BAREMETAL_E2E_DEBUG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}

	return slog.New(slog.DiscardHandler)
}

type stubDist struct{ dir string }

func (s stubDist) Ensure(context.Context, string, string, string) (*runner.Distribution, error) {
	return &runner.Distribution{Tag: "v0.0.0", Dir: s.dir}, nil
}

func pool(name string, max int) config.Pool {
	return config.Pool{
		Name: name, OS: "linux", Arch: "amd64", Executor: "native", Labels: []string{name}, MaxRunners: max,
		Runner: resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 10 * resources.GiB},
	}
}

// rig is one controller plus any number of agents.
type rig struct {
	t      *testing.T
	gh     *fakegithub.Server
	root   string
	cfg    *config.Config
	pools  []config.Pool
	store  *storage.Store // the test's own handle on the controller database
	ctrl   *ctrlProc
	agents map[string]*agentProc
	nodeFn func(*controller.Config)
}

type ctrlProc struct {
	cancel context.CancelFunc
	done   chan error
	addr   string
}

type agentProc struct {
	name   string
	id     string
	work   string
	cfg    *config.Config
	proxy  *Proxy
	cancel context.CancelFunc
	done   chan error
}

func newRig(t *testing.T, pools ...config.Pool) *rig {
	t.Helper()

	root := t.TempDir()
	r := &rig{t: t, gh: fakegithub.New("o", "r"), root: root, pools: pools, agents: map[string]*agentProc{}}
	t.Cleanup(r.gh.Close)

	dataDir := filepath.Join(root, "controller")
	r.cfg = &config.Config{Mode: config.ModeController, DataDir: dataDir, Controller: config.ControllerConfig{Listen: "127.0.0.1:0"}}
	r.cfg.ApplyDefaults()

	if err := app.EnsureDirs(r.cfg); err != nil {
		t.Fatal(err)
	}

	var err error
	if r.store, err = storage.Open(context.Background(), app.DBPath(r.cfg)); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = r.store.Close() })

	t.Cleanup(func() {
		for _, a := range r.agents {
			a.stop()
		}

		r.stopController()
	})

	return r
}

// startController (re)starts the controller on a fresh port and retargets agent proxies.
func (r *rig) startController() {
	r.t.Helper()

	cl, err := github.New(github.Config{URL: r.gh.ConfigURL(), Token: "pat-for-tests", Logger: testLogger()})
	if err != nil {
		r.t.Fatal(err)
	}

	cc := controller.Config{
		Target: config.Target{URL: r.gh.ConfigURL()}, Pools: r.pools, Version: "dist-test",
		Runner:         config.RunnerConfig{Version: "v0.0.0", IdleGrace: config.Duration(time.Hour)},
		TickInterval:   100 * time.Millisecond,
		FailureBackoff: backoff.Policy{Base: 50 * time.Millisecond, Max: 200 * time.Millisecond, Factor: 2},
		Backoff:        backoff.Policy{Base: 20 * time.Millisecond, Max: 100 * time.Millisecond, Factor: 2},
		NodeLostAfter:  time.Hour,
	}
	if r.nodeFn != nil {
		r.nodeFn(&cc)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p := &ctrlProc{cancel: cancel, done: make(chan error, 1), addr: lis.Addr().String()}

	go func() {
		p.done <- app.RunControllerCore(ctx, r.cfg, app.ControllerDeps{Config: cc, GitHub: controller.FromClient(cl), Listener: lis}, testLogger())
	}()

	r.ctrl = p

	for _, a := range r.agents {
		a.proxy.SetUpstream(p.addr)
	}
}

func (r *rig) stopController() {
	if r.ctrl == nil {
		return
	}

	r.ctrl.cancel()

	select {
	case <-r.ctrl.done: //nolint:errcheck // test teardown
	case <-time.After(30 * time.Second):
		r.t.Error("controller did not stop")
	}

	r.ctrl = nil
}

// enroll issues a token and enrolls a new agent identity (the real flow).
func (r *rig) enroll(name string, cpus int) *agentProc {
	r.t.Helper()

	ca, err := enrollment.LoadOrCreateCA(app.ControllerPKIDir(r.cfg), nil)
	if err != nil {
		r.t.Fatal(err)
	}

	proxy, err := NewProxy(r.ctrl.addr)
	if err != nil {
		r.t.Fatal(err)
	}

	r.t.Cleanup(proxy.Close)

	tok, err := enrollment.NewToken(context.Background(), r.store, ca, proxy.Addr(), time.Hour, name)
	if err != nil {
		r.t.Fatal(err)
	}

	key, csr, err := enrollment.GenerateCSR(name)
	if err != nil {
		r.t.Fatal(err)
	}

	res, err := rpc.Enroll(context.Background(), tok, "", name, csr)
	if err != nil {
		r.t.Fatal(err)
	}

	dir := filepath.Join(r.root, "agent-"+name)
	acfg := &config.Config{Mode: config.ModeAgent, DataDir: dir, Agent: config.AgentConfig{Controller: proxy.Addr()}, Node: config.NodeConfig{Name: name}}
	acfg.ApplyDefaults()

	if err := app.EnsureDirs(acfg); err != nil {
		r.t.Fatal(err)
	}

	if err := enrollment.SavePKI(app.AgentPKIDir(acfg), key, res.NodeID, res.ClientCert, res.CAPEM, false); err != nil {
		r.t.Fatal(err)
	}

	a := &agentProc{name: name, id: res.NodeID, work: acfg.Node.WorkDir, cfg: acfg, proxy: proxy}
	r.agents[name] = a
	_ = cpus

	return a
}

func (r *rig) agentConfig(a *agentProc, cpus int, _ bool) agent.Config {
	host := append(os.Environ(), "FAKE_RUNNER_MODE=gate")

	return agent.Config{
		NodeID: a.id, Name: a.name, WorkRoot: a.work, DiagDir: filepath.Join(a.cfg.DataDir, "diag"),
		Host:      resources.Host{OS: "linux", Arch: "amd64", CPUs: cpus + 1, Memory: 64 * resources.GiB, DiskFree: 1000 * resources.GiB},
		Reserve:   resources.Reserve{CPU: resources.Cores(1), Memory: resources.GiB},
		Executors: map[string]executor.Executor{"native": native.New(native.Options{WorkRoot: a.work, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})},
		Dist:      stubDist{dir: testutil.FakeRunnerDir(r.t)}, StopGrace: 2 * time.Second,
		DiskFree:       func(string) (resources.Bytes, error) { return 1000 * resources.GiB, nil },
		CleanupBackoff: backoff.Policy{Base: time.Millisecond, Max: 10 * time.Millisecond, Factor: 2},
		Logger:         testLogger().With("agent", a.name),
	}
}

// start launches the agent through the production wiring (app.RunAgentCore).
func (r *rig) start(a *agentProc, cpus int) {
	r.t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	a.cancel, a.done = cancel, make(chan error, 1)

	acfg := r.agentConfig(a, cpus, false)

	go func() {
		a.done <- app.RunAgentCore(ctx, a.cfg, acfg, testLogger(), func(c *rpc.ClientConfig) {
			c.Backoff = backoff.Policy{Base: 20 * time.Millisecond, Max: 100 * time.Millisecond, Factor: 2}
			c.ReportEvery = 200 * time.Millisecond
		})
	}()
}

func (a *agentProc) stop() {
	if a.cancel == nil {
		return
	}

	a.cancel()

	select {
	case <-a.done: //nolint:errcheck // test teardown
	case <-time.After(60 * time.Second):
	}

	a.cancel = nil
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(40 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for: %s", what)
}

func (r *rig) runners(active bool) []*runner.Instance {
	rs, _ := r.store.ListRunners(context.Background(), active)

	return rs
}

func (r *rig) byNode(state runner.State) map[string][]*runner.Instance {
	out := map[string][]*runner.Instance{}

	for _, x := range r.runners(true) {
		if x.State == state {
			out[x.NodeID] = append(out[x.NodeID], x)
		}
	}

	return out
}

func (r *rig) count(state runner.State) int {
	n := 0

	for _, x := range r.runners(true) {
		if x.State == state {
			n++
		}
	}

	return n
}

func (r *rig) waitScaleSet(name string) {
	r.t.Helper()
	eventually(r.t, "scale set "+name, func() bool { _, ok := r.gh.Snapshot().ScaleSets[name]; return ok })
}

func (r *rig) gate(a *agentProc, inst *runner.Instance, file string) {
	r.t.Helper()

	if err := os.WriteFile(filepath.Join(a.work, inst.ID, file), nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) agentFor(nodeID string) *agentProc {
	for _, a := range r.agents {
		if a.id == nodeID {
			return a
		}
	}

	r.t.Fatalf("no agent with id %s", nodeID)

	return nil
}

func (r *rig) waitNodes(n int) {
	r.t.Helper()
	eventually(r.t, "agents connected", func() bool {
		nodes, _ := r.store.ListNodes(context.Background())
		c := 0

		for _, x := range nodes {
			if len(x.Executors) > 0 && time.Since(x.LastSeen) < 30*time.Second {
				c++
			}
		}

		return c >= n
	})
}
