package app

import (
	"context"
	"log/slog"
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

// TestStandaloneEndToEnd drives the real standalone wiring (store, controller,
// local agent, native executor, official SDK adapter) against the fake GitHub
// service and a fake runner, including startup recovery and graceful shutdown.
func TestStandaloneEndToEnd(t *testing.T) {
	root := t.TempDir()

	cfg := &config.Config{DataDir: filepath.Join(root, "data")}
	cfg.ApplyDefaults()
	cfg.Node.WorkDir = filepath.Join(root, "work")
	cfg.Runner.StopGrace = config.Duration(2 * time.Second)

	if err := EnsureDirs(cfg); err != nil {
		t.Fatal(err)
	}

	// Leftovers from a "previous crash" must be cleaned at startup.
	stale := filepath.Join(cfg.Node.WorkDir, "rstale")
	if err := os.MkdirAll(stale, 0o750); err != nil {
		t.Fatal(err)
	}

	fake := fakegithub.New("o", "r")
	defer fake.Close()

	gh, err := github.New(github.Config{URL: fake.ConfigURL(), Token: "tok", Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	pool := config.Pool{
		Name: "baremetal-test", OS: "linux", Arch: "amd64", Executor: "native", Labels: []string{"baremetal-test"}, MaxRunners: 4,
		Runner: resources.Spec{CPU: resources.Cores(1), Memory: resources.GiB, Disk: resources.GiB},
	}

	cc := controller.Config{
		Target: config.Target{URL: fake.ConfigURL()}, Pools: []config.Pool{pool}, Version: "test",
		Runner: config.RunnerConfig{Version: "v0.0.0", IdleGrace: config.Duration(time.Hour)}, TickInterval: 100 * time.Millisecond,
		FailureBackoff: backoff.Policy{Base: 50 * time.Millisecond, Max: 200 * time.Millisecond, Factor: 2},
		Backoff:        backoff.Policy{Base: 20 * time.Millisecond, Max: 100 * time.Millisecond, Factor: 2},
	}

	hostEnv := append(os.Environ(), "FAKE_RUNNER_MODE=gate")
	acfg := agent.Config{
		NodeID: "local", Name: "local", WorkRoot: cfg.Node.WorkDir, DiagDir: DiagDir(cfg),
		Host:    resources.Host{OS: "linux", Arch: "amd64", CPUs: 5, Memory: 16 * resources.GiB, DiskFree: 500 * resources.GiB},
		Reserve: resources.Reserve{CPU: resources.Cores(1)},
		Executors: map[string]executor.Executor{"native": native.New(native.Options{
			WorkRoot: cfg.Node.WorkDir, HostEnv: hostEnv, EnvPassthrough: []string{"FAKE_RUNNER_MODE"},
		})},
		Dist: stubDist{dir: testutil.FakeRunnerDir(t)}, StopGrace: 2 * time.Second,
		DiskFree: func(string) (resources.Bytes, error) { return 500 * resources.GiB, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)

	go func() {
		done <- runStandalone(ctx, cfg, cc, acfg, controller.FromClient(gh), slog.New(slog.DiscardHandler))
	}()

	waitFor(t, "scale set registered", func() bool { _, ok := fake.Snapshot().ScaleSets["baremetal-test"]; return ok })

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale instance directory from a previous run was not cleaned at startup")
	}

	fake.QueueJob("baremetal-test")
	fake.QueueJob("baremetal-test")

	db, err := storage.Open(context.Background(), DBPath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	waitFor(t, "two runners ready", func() bool {
		rs, _ := db.ListRunners(context.Background(), true)
		n := 0

		for _, r := range rs {
			if r.State == runner.Ready {
				n++
			}
		}

		return n == 2
	})

	// The status published for the CLI is fresh and describes the pool.
	waitFor(t, "status published", func() bool {
		raw, err := db.GetMeta(context.Background(), controller.StatusMetaKey)

		return err == nil && raw != ""
	})

	// Graceful shutdown stops the runners, cleans their directories and closes the session.
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("standalone returned %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("standalone did not shut down")
	}

	entries, _ := os.ReadDir(cfg.Node.WorkDir)
	if len(entries) != 0 {
		t.Fatalf("runner directories left behind after shutdown: %v", entries)
	}

	waitFor(t, "session closed", func() bool { return fake.Snapshot().OpenSessions["baremetal-test"] == 0 })
}

func waitFor(t *testing.T, what string, cond func() bool) {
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

func TestNodeID(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"Mac mini.local": "Mac-mini-local", "": "node", "ok_name-1": "ok_name-1"} {
		if got := NodeID(in); got != want {
			t.Errorf("NodeID(%q)=%q want %q", in, got, want)
		}
	}

	if got := NodeID(string(make([]byte, 100))); len(got) != 60 {
		t.Errorf("long ids must be truncated to 60, got %d", len(got))
	}
}

func TestCheckExecutorsAvailable(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Pools: []config.Pool{{Name: "p", OS: "linux", Arch: "amd64", Executor: "wasm"}}}
	if err := checkExecutorsAvailable(context.Background(), cfg); err == nil {
		t.Fatal("unknown executor must be rejected, not silently replaced")
	}

	cfg = &config.Config{Pools: []config.Pool{{Name: "p", OS: "plan9", Arch: "mips", Executor: "native"}}}
	if err := checkExecutorsAvailable(context.Background(), cfg); err == nil {
		t.Fatal("pool targeting another platform must be rejected in standalone mode")
	}
}
