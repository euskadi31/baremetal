package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/rpc"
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
configuration file. No GitHub credentials are needed or stored.

Re-running join on an enrolled machine is refused unless --force is given;
re-enrolling needs a fresh token and replaces (revokes) the old identity.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if token == "" {
				token = os.Getenv("BAREMETAL_JOIN_TOKEN")
			}

			return runJoin(cmd, gf, controllerAddr, token, name, force)
		},
	}

	c.Flags().StringVar(&controllerAddr, "controller", "", "controller host:port (default: the address inside the token)")
	c.Flags().StringVar(&token, "token", "", "enrollment token from `baremetal nodes invite` (or $BAREMETAL_JOIN_TOKEN)")
	c.Flags().StringVar(&name, "name", "", "node name (default: host name)")
	c.Flags().BoolVar(&force, "force", false, "re-enroll an already enrolled machine or replace an existing configuration")

	return c
}

func runJoin(cmd *cobra.Command, gf *globalFlags, controllerAddr, token, name string, force bool) error {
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

	cfgPath := gf.configPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}

	cfg, err := existingOrNewAgentConfig(cfgPath, force)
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

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}

	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Enrolled as node %q (id %s) with controller %s.\n  identity:      %s (owner-only permissions)\n  configuration: %s\n\n"+
		"Start the agent with:  baremetal run --config %s\n", name, res.NodeID, addr, pkiDir, cfgPath, cfgPath)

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
func existingOrNewAgentConfig(path string, force bool) (*config.Config, error) {
	cfg, err := config.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		c := &config.Config{Mode: config.ModeAgent}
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
	)

	c := &cobra.Command{
		Use:   "invite",
		Short: "Create a one-time token to enroll a new machine",
		Long: `Creates a single-use enrollment token (default lifetime 1h, at most 7d). The
token contains the controller's address and CA certificate; give it to the new
machine's "baremetal join". Only a hash is stored on the controller, the token
is shown once, and it can be revoked with "baremetal nodes revoke-invite".

Treat the token like a password until it is used or expires.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, true)
			if err != nil {
				return err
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

			join := fmt.Sprintf("baremetal join --controller %s --token %s", address, tok.Encode())

			if jsonOut {
				return printJSON(cmd.OutOrStdout(), map[string]any{
					"token": tok.Encode(), "controller": address, "expires": tok.ExpiresAt().UTC().Format(time.RFC3339),
					"ca_fingerprint": tok.Fingerprint, "join_command": join,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Enrollment token (single use, expires %s):\n\n  %s\n\n"+
				"On the new machine run:\n\n  %s\n\nController CA fingerprint (SHA-256): %s\n",
				tok.ExpiresAt().Format(time.RFC3339), tok.Encode(), join, tok.Fingerprint)

			return nil
		},
	}

	c.Flags().DurationVar(&ttl, "ttl", enrollment.DefaultTTL, "how long the token is valid (max 168h)")
	c.Flags().StringVar(&hint, "name-hint", "", "optional label recorded with the token (e.g. the intended machine)")
	c.Flags().StringVar(&address, "address", "", "controller host:port agents should dial (default: controller.advertise or controller.listen)")
	c.Flags().BoolVar(&jsonOut, "json", false, "output JSON")

	return c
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
