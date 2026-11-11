// Package e2e runs the real controller, scheduler, agent, native executor and
// the official scale set SDK (through internal/github) against a local fake of
// the GitHub service. No network and no credentials are needed. A fake runner
// binary stands in for the official runner.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
	"github.com/euskadi31/baremetal/internal/testutil"
	"github.com/euskadi31/baremetal/test/fakegithub"
)

type stubDist struct{ dir string }

func (s stubDist) Ensure(context.Context, string, string, string) (*runner.Distribution, error) {
	return &runner.Distribution{Tag: "v0.0.0", Dir: s.dir}, nil
}

type rig struct {
	t      *testing.T
	gh     *fakegithub.Server
	store  *storage.Store
	dbPath string
	work   string
	ctx    context.Context
	cancel context.CancelFunc
	ctrl   *controller.Controller
	agent  *agent.Agent
	done   chan struct{}
	pools  []config.Pool
}

func pool(name string, max int) config.Pool {
	return config.Pool{
		Name: name, OS: "linux", Arch: "amd64", Executor: "native", Labels: []string{name}, MaxRunners: max,
		Runner: resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 10 * resources.GiB},
	}
}

func newRig(t *testing.T, pools ...config.Pool) *rig {
	t.Helper()

	root := t.TempDir()
	r := &rig{t: t, gh: fakegithub.New("o", "r"), dbPath: filepath.Join(root, "state.db"), work: filepath.Join(root, "work")}
	t.Cleanup(r.gh.Close)

	var err error
	if r.store, err = storage.Open(context.Background(), r.dbPath); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = r.store.Close() })

	r.ctx, r.cancel = context.WithCancel(context.Background())
	t.Cleanup(r.cancel)

	host := append(os.Environ(), "FAKE_RUNNER_MODE=gate")
	r.agent, _, err = agent.NewLocal(r.ctx, agent.Config{
		NodeID: "n1", Name: "n1", WorkRoot: r.work,
		Host:      resources.Host{OS: "linux", Arch: "amd64", CPUs: 9, Memory: 64 * resources.GiB, DiskFree: 1000 * resources.GiB},
		Reserve:   resources.Reserve{CPU: resources.Cores(1), Memory: resources.GiB},
		Executors: map[string]executor.Executor{"native": native.New(native.Options{WorkRoot: r.work, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})},
		Dist:      stubDist{dir: testutil.FakeRunnerDir(t)}, StopGrace: 2 * time.Second,
		DiskFree:       func(string) (resources.Bytes, error) { return 1000 * resources.GiB, nil },
		CleanupBackoff: backoff.Policy{Base: time.Millisecond, Max: 10 * time.Millisecond, Factor: 2},
	}, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		r.stop()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		_ = r.agent.Shutdown(ctx)
		r.agent.Wait()
	})

	r.pools = pools

	return r
}

// start launches a controller over the rig's database and attaches the agent.
func (r *rig) start() {
	r.t.Helper()

	cl, err := github.New(github.Config{URL: r.gh.ConfigURL(), Token: "pat-for-tests", Logger: testLogger()})
	if err != nil {
		r.t.Fatal(err)
	}

	r.ctx, r.cancel = context.WithCancel(context.Background())

	c, err := controller.New(controller.Config{
		Target: config.Target{URL: r.gh.ConfigURL()}, Pools: r.pools, Version: "e2e",
		Runner:         config.RunnerConfig{Version: "v0.0.0", IdleGrace: config.Duration(time.Hour)},
		TickInterval:   100 * time.Millisecond,
		FailureBackoff: backoff.Policy{Base: 50 * time.Millisecond, Max: 200 * time.Millisecond, Factor: 2},
		Backoff:        backoff.Policy{Base: 20 * time.Millisecond, Max: 100 * time.Millisecond, Factor: 2},
	}, r.store, controller.FromClient(cl), nil, testLogger())
	if err != nil {
		r.t.Fatal(err)
	}

	r.ctrl, r.done = c, make(chan struct{})

	go func() { _ = c.Run(r.ctx); close(r.done) }()

	pipe := newPipe(r.agent)
	r.agent.SetEmit(pipe.Emit)

	if err := c.AddNode(r.ctx, pipe); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) stop() {
	if r.cancel != nil {
		r.cancel()
	}

	if r.done != nil {
		select {
		case <-r.done:
		case <-time.After(30 * time.Second):
			r.t.Error("controller did not stop")
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for: %s", what)
}

func (r *rig) gate(runnerName, file string) {
	r.t.Helper()

	// Instance IDs are "r<id>", runner names "baremetal-r<id>".
	id := runnerName[len("baremetal-"):]
	if err := os.WriteFile(filepath.Join(r.work, id, file), nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) readyRunners() []string {
	rs, _ := r.store.ListRunners(context.Background(), true)

	var out []string

	for _, x := range rs {
		if x.State == runner.Ready {
			out = append(out, x.RunnerName)
		}
	}

	return out
}

func (r *rig) states() map[runner.State]int {
	rs, _ := r.store.ListRunners(context.Background(), false)
	out := map[runner.State]int{}

	for _, x := range rs {
		out[x.State]++
	}

	return out
}
