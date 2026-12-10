package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/rpc"
	"github.com/euskadi31/baremetal/internal/service"
	"github.com/euskadi31/baremetal/internal/storage"
)

// controllerLocalAgent is set by `baremetal controller --local-agent`.
var controllerLocalAgent bool

func init() {
	modeRunners[config.ModeController] = func(ctx context.Context, cfg *config.Config, rt *app.Runtime) error {
		return app.RunController(ctx, cfg, buildInfo(), rt.Log, rt.Redactor, app.ControllerOptions{LocalAgent: controllerLocalAgent})
	}

	modeRunners[config.ModeAgent] = func(ctx context.Context, cfg *config.Config, rt *app.Runtime) error {
		return app.RunAgent(ctx, cfg, buildInfo(), rt.Log)
	}

	extraCommands = append(extraCommands, newControllerCmd, newAgentCmd, newJoinCmd)
	nodesSubcommands = append(nodesSubcommands, newInviteCmd, newRevokeInviteCmd)
}

func newControllerCmd(gf *globalFlags) *cobra.Command {
	var logFile bool

	c := &cobra.Command{
		Use:   "controller",
		Short: "Run the central controller that remote agents connect to",
		Long: `Runs the controller: GitHub integration, scheduling across nodes, and the
mutual-TLS endpoint (controller.listen, loopback by default) that remote agents
dial. Agents need no inbound ports. Use --local-agent to also run an agent on
this machine ("combined" operation).

Create enrollment tokens for new machines with: baremetal nodes invite`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runForeground(cmd, gf, config.ModeController, logFile)
		},
	}

	c.Flags().BoolVar(&controllerLocalAgent, "local-agent", false, "also run an agent on this machine")
	c.Flags().BoolVar(&logFile, "log-file", true, "also write logs to <data dir>/logs/baremetal.log (rotated)")

	return c
}

func newAgentCmd(gf *globalFlags) *cobra.Command {
	var logFile bool

	c := &cobra.Command{
		Use:   "agent",
		Short: "Run a remote agent that executes runners for a controller",
		Long: `Runs an agent enrolled with baremetal join. The agent dials the controller,
so no inbound port is needed, and needs no GitHub credentials. It keeps
supervising running jobs while the controller is temporarily unreachable.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runForeground(cmd, gf, config.ModeAgent, logFile)
		},
	}

	c.Flags().BoolVar(&logFile, "log-file", true, "also write logs to <data dir>/logs/baremetal.log (rotated)")

	return c
}

func newJoinCmd(gf *globalFlags) *cobra.Command {
	var (
		controllerAddr, token, name string
		force                       bool
		svc                         joinService
	)

	c := &cobra.Command{
		Use:   "join --token <token> [--controller <host:port>] [--name <node name>]",
		Short: "Enroll this machine as an agent of a controller",
		Long: `Redeems a one-time enrollment token created with "baremetal nodes invite" on the
controller. The token carries the controller's address and CA certificate; the
connection is verified against that CA, so a different or impersonated
controller is rejected before the token secret is sent.

On success this machine gets its own identity (a client certificate stored
under <data dir>/pki/agent with owner-only permissions) and an agent-mode
configuration file. No GitHub credentials are needed or stored. Baremetal is
then installed as an OS service and started (macOS: a LaunchAgent of the
current user; Linux: a systemd --user unit, or a system unit as root; Windows:
a Windows service, from an elevated shell). --no-service skips this.

Re-running join on an enrolled machine is refused unless --force is given;
re-enrolling needs a fresh token and replaces (revokes) the old identity.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if token == "" {
				token = os.Getenv("BAREMETAL_JOIN_TOKEN")
			}

			return runJoin(cmd, gf, controllerAddr, token, name, force, svc)
		},
	}

	c.Flags().StringVar(&controllerAddr, "controller", "", "controller host:port (default: the address inside the token)")
	c.Flags().StringVar(&token, "token", "", "enrollment token from `baremetal nodes invite` (or $BAREMETAL_JOIN_TOKEN)")
	c.Flags().StringVar(&name, "name", "", "node name (default: host name)")
	c.Flags().BoolVar(&force, "force", false, "re-enroll an already enrolled machine or replace an existing configuration")
	c.Flags().BoolVar(&svc.none, "no-service", false, "do not install an OS service")
	c.Flags().BoolVar(&svc.noStart, "no-start", false, "install the service but do not start it")
	svc.scope.name = service.DefaultName
	c.Flags().BoolVar(&svc.scope.user, "user", false, "per-user service (systemd --user / macOS LaunchAgent); default for non-root Linux users and for macOS")
	c.Flags().BoolVar(&svc.scope.system, "system", false, "machine-wide service (systemd system unit / macOS LaunchDaemon); needs root")
	c.Flags().BoolVar(&svc.scope.daemon, "daemon", false, "macOS: LaunchDaemon (needs root and --run-as). Jobs run outside the login session: no XCTest, Simulator or login keychain")
	c.Flags().StringVar(&svc.scope.runAs, "run-as", "", "unprivileged account that runs jobs for a system service (Linux default: baremetal)")

	return c
}

// joinService selects the OS service join installs.
type joinService struct {
	none, noStart bool
	scope         scopeFlags
}

// userScope reports whether the service runs for the current user (the
// platform defaults of `service install`).
func (s joinService) userScope(goos string, elevated bool) bool {
	f := s.scope

	return f.user || (goos == "darwin" && !f.daemon && !f.system) || (goos == "linux" && !elevated && !f.system)
}

// needsElevation reports, before the single-use token is spent, that the
// service cannot be installed with the current rights.
func (s joinService) needsElevation(goos string, elevated bool) error {
	if s.none || elevated {
		return nil
	}

	if goos == "windows" || !s.userScope(goos, elevated) {
		return errors.New("installing the Baremetal service needs elevated rights here: re-run from an elevated shell (root/Administrator), " +
			"or pass --no-service and run `baremetal run` yourself; the token has not been used")
	}

	return nil
}

func runJoin(cmd *cobra.Command, gf *globalFlags, controllerAddr, token, name string, force bool, svc joinService) error {
	if token == "" {
		return withCode(exitConfig, errors.New("--token is required (create one on the controller with `baremetal nodes invite`)"))
	}

	tok, err := enrollment.ParseToken(token)
	if err != nil {
		return withCode(exitConfig, err)
	}

	if tok.Expired(time.Now()) {
		return withCode(exitFailure, fmt.Errorf("%w: ask the controller's operator for a new one with `baremetal nodes invite`", enrollment.ErrExpired))
	}

	if _, err := resolveUserMode(runtime.GOOS, isElevated(), svc.scope); err != nil && !svc.none {
		return withCode(exitConfig, err)
	}

	if err := svc.needsElevation(runtime.GOOS, isElevated()); err != nil {
		return withCode(exitFailure, err)
	}

	// A system service needs a data directory its unprivileged account can
	// own (Linux as root: /var/lib/baremetal), like init.
	dataDir := defaultInitDataDir(runtime.GOOS, isElevated(), svc.none, svc.userScope(runtime.GOOS, isElevated()), os.Getenv)

	cfgPath := gf.configPath
	if cfgPath == "" {
		cfgPath = cmp.Or(os.Getenv("BAREMETAL_CONFIG"), filepath.Join(dataDir, "config.yaml"))
	}

	cfg, err := existingOrNewAgentConfig(cfgPath, force, filepath.Dir(cfgPath))
	if err != nil {
		return withCode(exitConfig, err)
	}

	pkiDir := app.AgentPKIDir(cfg)
	if enrollment.Enrolled(pkiDir) && !force {
		return withCode(exitConfig, fmt.Errorf("%w (%s); use --force with a fresh token to re-enroll", enrollment.ErrAlreadyEnrolled, pkiDir))
	}

	if name == "" {
		name = cfg.Node.Name
	}

	if name == "" {
		name, _ = os.Hostname()
	}

	addr := controllerAddr
	if addr == "" {
		addr = tok.Addr
	}

	key, csr, err := enrollment.GenerateCSR(name)
	if err != nil {
		return err
	}

	res, err := rpc.Enroll(cmd.Context(), tok, addr, name, csr)
	if err != nil {
		return withCode(authFailure(err), err)
	}

	if err := enrollment.SavePKI(pkiDir, key, res.NodeID, res.ClientCert, res.CAPEM, force); err != nil {
		return err
	}

	cfg.Mode, cfg.Agent.Controller, cfg.Node.Name = config.ModeAgent, addr, name
	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return withCode(exitConfig, err)
	}

	data, err := cfg.Marshal()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil { //nolint:gosec // G703: operator-chosen config path
		return err
	}

	if err := os.WriteFile(cfgPath, data, 0o600); err != nil { //nolint:gosec // G703: operator-chosen config path
		return err
	}

	out := cmd.OutOrStdout()

	fmt.Fprintf(out, "Enrolled as node %q (id %s) with controller %s.\n  identity:      %s (owner-only permissions)\n  configuration: %s\n\n",
		name, res.NodeID, addr, pkiDir, cfgPath)

	if svc.none {
		fmt.Fprintf(out, "Start the agent with:  baremetal run --config %s\n", cfgPath)

		return nil
	}

	if err := installServiceFor(cmd.Context(), gf, svc.scope, cfg, cfgPath, !svc.noStart, out); err != nil {
		return fmt.Errorf("enrolled, but the service could not be installed: %w\nStart the agent in the foreground with: baremetal run --config %s", err, cfgPath)
	}

	switch {
	case svc.noStart:
		fmt.Fprintln(out, "Service installed; start it with: baremetal service start")
	default:
		fmt.Fprintf(out, "Agent running as a service; it appears in `baremetal nodes list` on the controller.\n")
	}

	return nil
}

func authFailure(err error) int {
	if errors.Is(err, enrollment.ErrExpired) {
		return exitFailure
	}

	return exitAuth
}

// existingOrNewAgentConfig loads cfgPath if present (refusing to silently turn a
// controller/standalone configuration into an agent) or returns a fresh one.
func existingOrNewAgentConfig(path string, force bool, dataDir string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		c := &config.Config{Mode: config.ModeAgent, DataDir: dataDir}
		c.ApplyDefaults()

		return c, nil
	}

	if err != nil {
		return nil, err
	}

	if cfg.Mode != config.ModeAgent && !force {
		return nil, fmt.Errorf("%s is a %s configuration; refusing to overwrite it (use --config <other path> or --force)", path, cfg.Mode)
	}

	return cfg, nil
}

func newInviteCmd(gf *globalFlags) *cobra.Command {
	var (
		ttl     time.Duration
		hint    string
		address string
		jsonOut bool
		yes     bool
	)

	c := &cobra.Command{
		Use:   "invite",
		Short: "Create a one-time token to enroll a new machine",
		Long: `Creates a single-use enrollment token (default lifetime 1h, at most 7d). The
token contains the controller's address and CA certificate; give it to the new
machine's "baremetal join". Only a hash is stored on the controller, the token
is shown once, and it can be revoked with "baremetal nodes revoke-invite".
It prints the single line to run on the new machine.

On a machine set up by "baremetal init" (standalone), the first invite turns it
into the controller of the fleet, after confirmation: it then also listens for
agents (on every interface, so only on a trusted network), keeps running jobs
itself, and its service is restarted.

Treat the token like a password until it is used or expires.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, true)
			if err != nil {
				return err
			}

			if cfg.Mode == config.ModeStandalone {
				if cfg, err = acceptRemoteAgents(cmd, gf, cfg, address, yes); err != nil {
					return err
				}

				address = "" // now controller.advertise, with the port
			}

			if cfg.Mode != config.ModeController {
				return withCode(exitConfig, fmt.Errorf("this configuration runs in %q mode, which does not accept remote agents; set mode: controller", cfg.Mode))
			}

			if address == "" {
				address, err = app.ControllerAddress(cfg)
				if err != nil {
					return withCode(exitConfig, err)
				}
			}

			if err := app.EnsureDirs(cfg); err != nil {
				return err
			}

			ca, err := enrollment.LoadOrCreateCA(app.ControllerPKIDir(cfg), nil)
			if err != nil {
				return err
			}

			store, err := storage.Open(cmd.Context(), app.DBPath(cfg))
			if err != nil {
				return err
			}
			defer store.Close()

			tok, err := enrollment.NewToken(cmd.Context(), store, ca, address, ttl, hint)
			if err != nil {
				return withCode(exitConfig, err)
			}

			// The token carries the controller address: join needs nothing else.
			join := "baremetal join --token " + tok.Encode()
			unix := "curl -fsSL " + installURL + "/install.sh | sh -s -- -- join --token " + tok.Encode()
			windows := "& ([scriptblock]::Create((irm " + installURL + "/install.ps1))) -Run join,--token," + tok.Encode()

			if jsonOut {
				return printJSON(cmd.OutOrStdout(), map[string]any{
					"token": tok.Encode(), "controller": address, "expires": tok.ExpiresAt().UTC().Format(time.RFC3339),
					"ca_fingerprint": tok.Fingerprint, "join_command": join, "install_command": unix, "install_command_windows": windows,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "On the new machine, run this one line (installs Baremetal, enrolls the machine and\n"+
				"starts it as a service; the token is single use and expires %s):\n\n  %s\n\n"+
				"Windows (PowerShell):\n\n  %s\n\nAlready installed: %s\n\nController %s, CA fingerprint (SHA-256): %s\n",
				tok.ExpiresAt().Format(time.RFC3339), unix, windows, join, address, tok.Fingerprint)

			return nil
		},
	}

	c.Flags().DurationVar(&ttl, "ttl", enrollment.DefaultTTL, "how long the token is valid (max 168h)")
	c.Flags().StringVar(&hint, "name-hint", "", "optional label recorded with the token (e.g. the intended machine)")
	c.Flags().StringVar(&address, "address", "", "controller host:port agents should dial (default: controller.advertise or controller.listen)")
	c.Flags().BoolVar(&jsonOut, "json", false, "output JSON")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "on a standalone machine, turn it into a controller without asking")

	return c
}

// installURL serves install.sh and install.ps1.
const installURL = "https://baremetal.tools"

// acceptRemoteAgents turns this standalone machine into the controller of a
// fleet (it keeps running jobs), after confirmation, and restarts its service.
func acceptRemoteAgents(cmd *cobra.Command, gf *globalFlags, cfg *config.Config, address string, yes bool) (*config.Config, error) {
	cfgPath := cmp.Or(gf.configPath, config.DefaultConfigPath())
	out := cmd.ErrOrStderr()

	adv := address
	if adv == "" {
		a, err := app.LANAddress()
		if err != nil {
			return nil, withCode(exitConfig, err)
		}

		adv = a
	}

	_, port, _ := net.SplitHostPort(cmp.Or(cfg.Controller.Listen, config.DefaultControllerListen))

	fmt.Fprintf(out, "This machine runs Baremetal on its own. To add machines it becomes their controller, and keeps\n"+
		"running jobs itself:\n  - it listens for agents on port %s of every interface (only on a trusted network)\n"+
		"  - agents reach it at %s (otherwise pass --address <host>)\n", port, adv)

	ok, err := newPrompter(cmd, yes).confirm("Continue?", true)
	if err != nil {
		return nil, withCode(exitConfig, err)
	}

	if !ok {
		return nil, withCode(exitConfig, errors.New("aborted: nothing changed"))
	}

	if _, err := app.EnableRemoteAgents(cfgPath, adv); err != nil {
		return nil, withCode(exitConfig, err)
	}

	fmt.Fprintf(out, "Configuration updated (previous version kept as %s.bak).\n", cfgPath)

	if err := restartService(cmd.Context(), gf, out); err != nil {
		return nil, fmt.Errorf("restart the service to apply the new configuration: %w", err)
	}

	fmt.Fprintf(out, "If a firewall is active, allow TCP port %s.\n\n", port)

	return loadConfig(gf, true)
}

// restartService is replaced in tests, which must not touch the real service.
var restartService = restartServiceIfInstalled

// restartServiceIfInstalled restarts the default service so it picks up a
// changed configuration; without a service it says how to apply it.
func restartServiceIfInstalled(ctx context.Context, gf *globalFlags, out io.Writer) error {
	sc, _, err := newServiceCtx(gf, scopeFlags{name: service.DefaultName})
	if err != nil {
		return err
	}

	st, err := sc.mgr.Status(ctx, service.ExecRunner(), sc.spec)
	if err != nil || st.State == service.StateNotInstalled {
		fmt.Fprintln(out, "No Baremetal service is installed: restart `baremetal run` to apply the change.")

		return nil //nolint:nilerr // no service to restart
	}

	if err := sc.run(ctx, service.OpRestart, false, out); err != nil {
		return err
	}

	fmt.Fprintln(out, "Service restarted.")

	return nil
}

func newRevokeInviteCmd(gf *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke-invite <token>",
		Short: "Revoke an unused enrollment token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			store, err := openStore(cmd, cfg)
			if err != nil {
				return err
			}
			defer store.Close()

			if err := enrollment.Revoke(cmd.Context(), store, args[0]); err != nil {
				if errors.Is(err, storage.ErrTokenInvalid) {
					return withCode(exitFailure, errors.New("no such token on this controller"))
				}

				return withCode(exitFailure, err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), "token revoked")

			return nil
		},
	}
}
