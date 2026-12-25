package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"runtime"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/observability"
	"github.com/euskadi31/baremetal/internal/rpc"
	"github.com/euskadi31/baremetal/internal/storage"
)

// ControllerPKIDir holds the controller's CA (created on first use and reused
// across restarts so enrolled agents keep working).
func ControllerPKIDir(cfg *config.Config) string {
	return filepath.Join(cfg.DataDir, "pki", "controller")
}

// AgentPKIDir holds an agent's identity (client certificate, key, pinned CA).
func AgentPKIDir(cfg *config.Config) string { return filepath.Join(cfg.DataDir, "pki", "agent") }

// ControllerAddress returns the host:port agents should dial: the advertised
// address when set, otherwise the listen address. A wildcard listen address is
// not dialable and requires an explicit advertise address.
func ControllerAddress(cfg *config.Config) (string, error) {
	addr := cfg.Controller.Advertise
	if addr == "" {
		addr = cfg.Controller.Listen
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("controller address %q must be host:port: %w", addr, err)
	}

	if host == "" || host == "0.0.0.0" || host == "::" || port == "0" {
		return "", fmt.Errorf("controller address %q cannot be dialed by agents: set controller.advertise to the host:port agents should use", addr)
	}

	return addr, nil
}

// sanHosts lists the names/IPs to put in the controller certificate.
func sanHosts(cfg *config.Config) []string {
	var hosts []string

	for _, a := range []string{cfg.Controller.Advertise, cfg.Controller.Listen} {
		if h, _, err := net.SplitHostPort(a); err == nil && h != "" && h != "0.0.0.0" && h != "::" {
			hosts = append(hosts, h)
		}
	}

	return hosts
}

// ControllerOptions tunes RunController.
type ControllerOptions struct {
	// LocalAgent also runs an agent on the controller's own machine, in
	// process, alongside any remote agents ("combined" operation).
	LocalAgent bool
}

// RunController runs the central controller: GitHub integration, scheduling and
// the mutual-TLS endpoint that remote agents connect to.
func RunController(ctx context.Context, cfg *config.Config, bi BuildInfo, log *slog.Logger, red *observability.Redactor, opts ControllerOptions) error {
	if err := EnsureDirs(cfg); err != nil {
		return err
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	targets, err := GitHubTargets(cfg, bi, log, red)
	if err != nil {
		return err
	}

	if err := guardPublicRepos(ctx, cfg, log); err != nil {
		return err
	}

	deps := ControllerDeps{Config: controllerConfig(cfg, bi, targets)}

	if opts.LocalAgent || cfg.Controller.LocalAgent {
		acfg, err := AgentConfig(cfg, bi, log.With("component", "agent"))
		if err != nil {
			return err
		}

		deps.LocalAgent = &acfg
	}

	return RunControllerCore(ctx, cfg, deps, log)
}

// ControllerDeps are the injectable parts of controller mode (tests supply a
// fake GitHub and a fake-runner agent configuration).
type ControllerDeps struct {
	Config controller.Config
	// GitHub serves Config.Target/Config.Pools; unused when Config.Targets is set.
	GitHub controller.GitHub
	// LocalAgent, when set, runs an in-process agent with this configuration.
	LocalAgent *agent.Config
	// Listener overrides listening on cfg.Controller.Listen (tests use port 0).
	Listener net.Listener
}

// RunControllerCore is the dependency-injected core of controller mode.
func RunControllerCore(ctx context.Context, cfg *config.Config, deps ControllerDeps, log *slog.Logger) error {
	store, err := storage.Open(ctx, DBPath(cfg))
	if err != nil {
		return err
	}
	defer store.Close()

	ctrl, err := controller.New(deps.Config, store, deps.GitHub, nil, log.With("component", "controller"))
	if err != nil {
		return err
	}

	ca, err := enrollment.LoadOrCreateCA(ControllerPKIDir(cfg), nil)
	if err != nil {
		return fmt.Errorf("controller CA: %w", err)
	}

	lis := deps.Listener
	if lis == nil {
		nonLoopback, err := rpc.ListenAddr(cfg.Controller.Listen)
		if err != nil {
			return err
		}

		if nonLoopback {
			log.Warn("controller is listening on a non-loopback address: agents (and anyone who can reach this port) can attempt TLS connections. "+
				"Only agents with a client certificate from this controller's CA can connect; enrollment needs a one-time token. Restrict the port with a firewall.",
				"listen", cfg.Controller.Listen)
		}

		lis, err = net.Listen("tcp", cfg.Controller.Listen)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", cfg.Controller.Listen, err)
		}
	}
	defer lis.Close()

	srv := rpc.NewServer(rpc.ServerConfig{Registry: ctrl, Store: store, CA: ca, Logger: log, Hosts: sanHosts(cfg)})

	var (
		ag   *agent.Agent
		pipe interface{ Close() }
	)

	agentCtx, stopAgent := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAgent()

	if deps.LocalAgent != nil {
		a, p, err := agent.NewLocal(agentCtx, *deps.LocalAgent, 10*time.Second)
		if err != nil {
			return err
		}

		if cleaned, err := a.Recover(ctx); err != nil {
			log.Warn("startup cleanup incomplete", "error", err)
		} else if len(cleaned) > 0 {
			log.Info("cleaned leftovers from a previous run", "runners", len(cleaned))
		}

		if err := ctrl.AddNode(ctx, p); err != nil {
			return err
		}

		ag, pipe = a, p
	}

	log.Info("baremetal controller started", "version", deps.Config.Version, "github", targetURLs(deps.Config.Targets),
		"agents_listen", lis.Addr().String(), "ca_fingerprint", ca.Fingerprint(),
		"local_agent", ag != nil, "os", runtime.GOOS, "arch", runtime.GOARCH)
	logDeprecations(log, cfg)

	if cfg.Observability.MetricsListen != "" {
		go func() {
			if err := ServeMetrics(ctx, cfg.Observability.MetricsListen, ctrl.Status, log, nil); err != nil {
				log.Error("metrics endpoint stopped", "error", err)
			}
		}()
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)

	go func() { errCh <- ctrl.Run(runCtx) }()

	go func() { errCh <- srv.Serve(runCtx, lis) }()

	// Whichever ends first (or ctx cancellation) brings the other down.
	var runErr error

	remaining := 2

	select {
	case runErr = <-errCh:
		remaining--
	case <-ctx.Done():
	}

	cancel()

	for range remaining {
		<-errCh //nolint:errcheck // the serve error was already reported; this only waits for shutdown
	}

	if ag != nil {
		log.Info("shutting down: stopping local runners")

		sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer scancel()

		if err := ag.Shutdown(sctx); err != nil {
			log.Warn("runner shutdown incomplete", "error", err)
		}

		pipe.Close()
	}

	// Remote agents keep supervising their runners while the controller is down.
	return runErr
}

// RunAgent runs a remote agent: it dials the controller, executes runner
// lifecycle commands and reports back. It needs no GitHub credentials.
func RunAgent(ctx context.Context, cfg *config.Config, bi BuildInfo, log *slog.Logger) error {
	if err := EnsureDirs(cfg); err != nil {
		return err
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	acfg, err := AgentConfig(cfg, bi, log.With("component", "agent"))
	if err != nil {
		return err
	}

	return RunAgentCore(ctx, cfg, acfg, log, nil)
}

// RunAgentCore is the dependency-injected core of agent mode. tune, when
// non-nil, adjusts the transport settings (tests shorten reconnect delays).
func RunAgentCore(ctx context.Context, cfg *config.Config, acfg agent.Config, log *slog.Logger, tune func(*rpc.ClientConfig)) error {
	pki, err := enrollment.LoadPKI(AgentPKIDir(cfg))
	if err != nil {
		return err
	}

	if cfg.Agent.Controller == "" {
		return errors.New("agent.controller is not set; run `baremetal join`")
	}

	ccfg := rpc.ClientConfig{Addr: cfg.Agent.Controller, PKI: pki, Logger: log}
	if tune != nil {
		tune(&ccfg)
	}

	client := rpc.NewClient(ccfg)

	// The identity the controller verifies is the certificate's, not the config's.
	acfg.NodeID = pki.NodeID
	acfg.Emit = client.Emit

	// The agent outlives the connection (and the run context) so jobs keep
	// being supervised while the controller is unreachable and cleanup can finish.
	agentCtx, stopAgent := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAgent()

	ag, err := agent.New(agentCtx, acfg)
	if err != nil {
		return err
	}

	client.SetNode(ag)

	if cleaned, err := ag.Recover(ctx); err != nil {
		log.Warn("startup cleanup incomplete", "error", err)
	} else if len(cleaned) > 0 {
		log.Info("cleaned leftovers from a previous run", "runners", len(cleaned))
	}

	log.Info("baremetal agent started", "node", pki.NodeID, "controller", cfg.Agent.Controller, "os", runtime.GOOS, "arch", runtime.GOARCH)

	err = client.Run(ctx)

	log.Info("shutting down: stopping runners")

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acfg.StopGrace+time.Minute)
	defer cancel()

	if serr := ag.Shutdown(sctx); serr != nil {
		log.Warn("runner shutdown incomplete", "error", serr)
	}

	if errors.Is(err, context.Canceled) {
		return nil
	}

	return err
}
