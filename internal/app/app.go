// Package app wires Baremetal's components together for each operating mode.
// It is the only place that knows about all packages; everything below it is
// independently testable.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/container"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/executor/user"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/observability"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/scheduler"
	"github.com/euskadi31/baremetal/internal/secrets"
	"github.com/euskadi31/baremetal/internal/storage"
)

// BuildInfo identifies the running binary.
type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

// DBPath returns the controller database path for cfg.
func DBPath(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "state.db") }

// DiagDir returns the runner diagnostics directory for cfg.
func DiagDir(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "diagnostics") }

// LogPath returns the main log file path for cfg.
func LogPath(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "logs", "baremetal.log") }

// EnsureDirs creates the data directory layout with private permissions.
func EnsureDirs(cfg *config.Config) error {
	for _, d := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "logs"), cfg.Node.WorkDir, DiagDir(cfg)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}

	return nil
}

// GitHubClient builds the GitHub adapter from configuration, loading
// credentials from the environment or a restricted file. It registers the
// credentials with redactor so they never appear in logs.
func GitHubClient(cfg *config.Config, bi BuildInfo, log *slog.Logger, red *observability.Redactor) (*github.Client, error) {
	gc := github.Config{URL: cfg.GitHub.URL, RunnerGroup: cfg.GitHub.RunnerGroup, Version: bi.Version, Commit: bi.Commit, Logger: log}

	switch cfg.GitHub.Auth.Type {
	case "app":
		key, err := secrets.Load("", cfg.GitHub.Auth.App.PrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load GitHub App private key from %s: %w", cfg.GitHub.Auth.App.PrivateKeyFile, err)
		}

		red.Add(key)

		gc.App = &github.AppAuth{ClientID: cfg.GitHub.Auth.App.ClientID, InstallationID: cfg.GitHub.Auth.App.InstallationID, PrivateKey: executor.Secret(key)}
	default:
		tok, err := secrets.Load(cfg.GitHub.Auth.TokenEnv, cfg.GitHub.Auth.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("load GitHub token (env %s or file %s): %w", cfg.GitHub.Auth.TokenEnv, cfg.GitHub.Auth.TokenFile, err)
		}

		red.Add(tok)

		gc.Token = executor.Secret(tok)
	}

	return github.New(gc)
}

// Executors builds the executor set available to this node's configuration.
// Executors that cannot work on this host are still registered where the
// platform could support them, so Check reports an actionable reason instead
// of the pool silently falling back to a different isolation level.
func Executors(cfg *config.Config) map[string]executor.Executor {
	exs := map[string]executor.Executor{
		config.ExecNative: native.New(native.Options{
			WorkRoot: cfg.Node.WorkDir, Home: cfg.Executors.Native.Home, EnvPassthrough: cfg.Executors.Native.EnvPassthrough,
			ExtraPath: cfg.Executors.Native.ExtraPath, Caffeinate: cfg.Executors.Native.Caffeinate,
		}),
	}

	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if cfg.Executors.User.Account != "" {
			exs[config.ExecUser] = user.New(user.Options{
				Account: cfg.Executors.User.Account, WorkRoot: cfg.Node.WorkDir, EnvPassthrough: cfg.Executors.Native.EnvPassthrough,
				ExtraPath: cfg.Executors.Native.ExtraPath,
			})
		}
	}

	if runtime.GOOS == "linux" {
		c := cfg.Executors.Container
		exs[config.ExecContainer] = container.New(container.Options{
			Runtime: c.Runtime, DefaultImage: c.Image, PullPolicy: c.PullPolicy, PidsLimit: c.PidsLimit,
			Privileged: c.Privileged, MountDockerSocket: c.MountDockerSocket, Logger: slog.Default().With("executor", "container"),
		})
	}

	return exs
}

// NodeID derives a stable node ID from the node name.
func NodeID(name string) string {
	id := make([]rune, 0, len(name))

	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			id = append(id, r)
		default:
			id = append(id, '-')
		}
	}

	if len(id) == 0 {
		return "node"
	}

	if len(id) > 60 {
		id = id[:60]
	}

	return string(id)
}

// AgentConfig builds the agent configuration for this machine.
func AgentConfig(cfg *config.Config, bi BuildInfo, log *slog.Logger) (agent.Config, error) {
	host, err := resources.DetectHost(cfg.Node.WorkDir)
	if err != nil {
		return agent.Config{}, err
	}

	return agent.Config{
		NodeID: NodeID(cfg.Node.Name), Name: cfg.Node.Name, WorkRoot: cfg.Node.WorkDir, DiagDir: DiagDir(cfg),
		Host: host, Reserve: cfg.Node.EffectiveReserve(host), MaxRunners: cfg.Node.MaxRunners, CPUOvercommit: cfg.Node.CPUOvercommit,
		Labels: cfg.Node.Labels, Executors: Executors(cfg), Dist: runner.NewCache(cfg.Runner.CacheDir),
		StopGrace: cfg.Runner.StopGrace.Std(), ReadyFallback: 20 * time.Second, MinFreeDisk: resources.GiB,
		Version: bi.Version, Logger: log,
	}, nil
}

// controllerConfig derives the controller configuration.
func controllerConfig(cfg *config.Config, bi BuildInfo) (controller.Config, error) {
	target, err := config.ParseGitHubURL(cfg.GitHub.URL)
	if err != nil {
		return controller.Config{}, err
	}

	return controller.Config{
		Target: target, Pools: cfg.Pools, Runner: cfg.Runner, Version: bi.Version, Strategy: scheduler.LeastLoaded,
		StartTimeout: cfg.Runner.RegistrationTimeout.Std(),
	}, nil
}

// RunStandalone runs the controller and a local agent in one process until ctx
// is cancelled. On shutdown it stops local runners (jobs they are executing are
// cancelled) and cleans up.
func RunStandalone(ctx context.Context, cfg *config.Config, bi BuildInfo, log *slog.Logger, red *observability.Redactor) error {
	if err := EnsureDirs(cfg); err != nil {
		return err
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	gh, err := GitHubClient(cfg, bi, log, red)
	if err != nil {
		return err
	}

	if err := checkExecutorsAvailable(ctx, cfg); err != nil {
		return err
	}

	// Fail closed before registering anything if a public repository would run
	// untrusted code on a non-isolated executor.
	if err := PublicRepoGuard(ctx, cfg, PATVisibility(cfg), log); err != nil {
		return err
	}

	cc, err := controllerConfig(cfg, bi)
	if err != nil {
		return err
	}

	acfg, err := AgentConfig(cfg, bi, log.With("component", "agent"))
	if err != nil {
		return err
	}

	return runStandalone(ctx, cfg, cc, acfg, controller.FromClient(gh), log)
}

// runStandalone is the dependency-injected core of standalone mode: it opens
// the store, starts the controller and a local agent, and shuts down cleanly.
// Tests drive it with a fake GitHub and a fake runner.
func runStandalone(ctx context.Context, cfg *config.Config, cc controller.Config, acfg agent.Config, gh controller.GitHub, log *slog.Logger) error {
	store, err := storage.Open(ctx, DBPath(cfg))
	if err != nil {
		return err
	}
	defer store.Close()

	ctrl, err := controller.New(cc, store, gh, nil, log.With("component", "controller"))
	if err != nil {
		return err
	}

	// The agent outlives the controller context so it can clean up on shutdown.
	agentCtx, stopAgent := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAgent()

	ag, pipe, err := agent.NewLocal(agentCtx, acfg, 10*time.Second)
	if err != nil {
		return err
	}

	// A previous crash may have left runner directories or processes behind.
	if cleaned, err := ag.Recover(ctx); err != nil {
		log.Warn("startup cleanup incomplete", "error", err)
	} else if len(cleaned) > 0 {
		log.Info("cleaned leftovers from a previous run", "runners", len(cleaned))
	}

	if err := ctrl.AddNode(ctx, pipe); err != nil {
		return err
	}

	log.Info("baremetal standalone started", "version", cc.Version, "github", cc.Target.URL, "pools", len(cc.Pools), "os", runtime.GOOS, "arch", runtime.GOARCH)

	if cfg.Observability.MetricsListen != "" {
		go func() {
			if err := ServeMetrics(ctx, cfg.Observability.MetricsListen, ctrl.Status, log, nil); err != nil {
				log.Error("metrics endpoint stopped", "error", err)
			}
		}()
	}

	runErr := ctrl.Run(ctx)

	// Shutdown: stop local runners and wait for cleanup, bounded.
	log.Info("shutting down: stopping runners")

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Runner.StopGrace.Std()+time.Minute)
	defer cancel()

	if err := ag.Shutdown(sctx); err != nil {
		log.Warn("runner shutdown incomplete", "error", err)
	}

	pipe.Close()

	return runErr
}

// checkExecutorsAvailable fails fast, with a clear message, when a pool needs
// an executor this host cannot provide. It never falls back silently.
func checkExecutorsAvailable(ctx context.Context, cfg *config.Config) error {
	exs := Executors(cfg)

	for _, p := range cfg.Pools {
		ex, ok := exs[p.Executor]
		if !ok {
			return fmt.Errorf("pool %q: executor %q is not available in this build or on this platform", p.Name, p.Executor)
		}

		if err := ex.Check(ctx); err != nil {
			return fmt.Errorf("pool %q: %w", p.Name, err)
		}

		if p.OS != runtime.GOOS || p.Arch != runtime.GOARCH {
			return fmt.Errorf("pool %q targets %s/%s but this standalone node is %s/%s; use controller mode with a matching agent, or fix the pool", p.Name, p.OS, p.Arch, runtime.GOOS, runtime.GOARCH)
		}
	}

	return nil
}

// ErrNotRunning is returned when no controller state exists yet.
var ErrNotRunning = errors.New("no controller state found: has `baremetal run` or the service ever started?")

// Runtime carries the logger and redactor shared by a running mode.
type Runtime struct {
	Log      *slog.Logger
	Redactor *observability.Redactor
}
