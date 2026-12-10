package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/service"
)

func init() { extraCommands = append(extraCommands, newServiceCmd) }

// scopeFlags select where and as whom the service runs.
type scopeFlags struct {
	user, system, daemon bool
	runAs                string
	name                 string
	dryRun               bool
}

func (f *scopeFlags) bind(c *cobra.Command) {
	c.Flags().BoolVar(&f.user, "user", false, "per-user service (systemd --user / macOS LaunchAgent); default for non-root Linux users and for macOS")
	c.Flags().BoolVar(&f.system, "system", false, "machine-wide service (systemd system unit / macOS LaunchDaemon); needs root")
	c.Flags().BoolVar(&f.daemon, "daemon", false, "macOS: install a LaunchDaemon (alias of --system; needs root and --run-as). Jobs run outside the login session: no XCTest, Simulator or login keychain")
	c.Flags().StringVar(&f.runAs, "run-as", "", "unprivileged account that runs jobs for system scope (Linux default: baremetal, created if missing)")
	c.Flags().StringVar(&f.name, "name", service.DefaultName, "service name")
	c.Flags().BoolVar(&f.dryRun, "dry-run", false, "print exactly what would be written and executed, change nothing")
}

// resolveUserMode applies the scope flags and platform defaults.
func resolveUserMode(goos string, elevated bool, f scopeFlags) (bool, error) {
	sys := f.system || f.daemon

	if f.user && sys {
		return false, errors.New("--user and --system/--daemon are mutually exclusive")
	}

	if f.daemon && goos != "darwin" {
		return false, errors.New("--daemon only applies to macOS; use --system for a systemd system service")
	}

	switch goos {
	case "windows":
		if f.user {
			return false, errors.New("windows services are machine-wide; --user is not supported")
		}

		return false, nil
	case "linux", "darwin":
		switch {
		case f.user:
			return true, nil
		case sys:
			return false, nil
		}

		return service.DefaultUserMode(goos, elevated), nil
	}

	return false, fmt.Errorf("%w: %s", service.ErrUnsupported, goos)
}

func serviceOptions() service.Options {
	o := service.Options{UID: os.Getuid()}
	o.Home, _ = os.UserHomeDir()

	if u, err := user.Current(); err == nil {
		o.Username = u.Username
	}

	return o
}

// buildServiceSpec assembles the Spec for the current binary and config.
func buildServiceSpec(f scopeFlags, userMode bool, cfgPath string, dataDir string, stopGrace time.Duration) (service.Spec, error) {
	exe, err := os.Executable()
	if err != nil {
		return service.Spec{}, fmt.Errorf("locate the baremetal executable: %w", err)
	}

	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}

	abs, err := filepath.Abs(cfgPath)
	if err != nil {
		return service.Spec{}, err
	}

	sp := service.Spec{
		Name: f.name, Exec: exe, Args: []string{"run", "--config", abs}, WorkDir: dataDir, DataDir: dataDir,
		UserMode: userMode, RunAs: f.runAs, StopGrace: stopGrace,
	}

	if !userMode && sp.RunAs == "" && runtime.GOOS == "linux" {
		sp.RunAs = service.DefaultRunAs
	}

	if runtime.GOOS == "darwin" {
		sp.LogFile = filepath.Join(dataDir, "logs", "launchd.log")
	}

	return sp, nil
}

type serviceCtx struct {
	mgr      service.Manager
	spec     service.Spec
	userMode bool
}

func newServiceCtx(gf *globalFlags, f scopeFlags) (*serviceCtx, *config.Config, error) {
	um, err := resolveUserMode(runtime.GOOS, isElevated(), f)
	if err != nil {
		return nil, nil, withCode(exitConfig, err)
	}

	mgr, err := service.New(runtime.GOOS, serviceOptions())
	if err != nil {
		return nil, nil, withCode(exitFailure, err)
	}

	cfgPath := gf.configPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}

	cfg, _ := config.Load(cfgPath) // best effort: service control works without a valid config

	dataDir, grace := config.DefaultDataDir(), 30*time.Second

	if cfg != nil {
		dataDir, grace = cfg.DataDir, cfg.Runner.StopGrace.Std()
	}

	daemon := runtime.GOOS == "darwin" && !um && f.runAs != ""
	if daemon && !configSetsDataDir(cfgPath) {
		// Under sudo the default data directory is root's. The daemon runs as
		// --run-as and the configuration lives in its data directory.
		if abs, err := filepath.Abs(cfgPath); err == nil {
			dataDir = filepath.Dir(abs)
		}
	}

	sp, err := buildServiceSpec(f, um, cfgPath, dataDir, grace)
	if err != nil {
		return nil, nil, err
	}

	if daemon {
		// launchd gives a daemon neither the account's HOME nor Baremetal's
		// data directory: set both so it resolves the same paths as `join`.
		sp.Env = map[string]string{"BAREMETAL_DATA_DIR": dataDir}
		if u, err := user.Lookup(f.runAs); err == nil && u.HomeDir != "" {
			sp.Env["HOME"] = u.HomeDir
		}
	}

	return &serviceCtx{mgr: mgr, spec: sp, userMode: um}, cfg, nil
}

func (s *serviceCtx) run(ctx context.Context, op service.Op, dry bool, out io.Writer) error {
	acts, err := s.mgr.Plan(op, s.spec)
	if err != nil {
		return withCode(exitConfig, err)
	}

	if dry {
		fmt.Fprintf(out, "# %s %s (%s)\n", op, s.spec.Name, s.mgr.Kind())
	}

	err = service.Apply(ctx, acts, service.ApplyOptions{Elevated: isElevated(), DryRun: dry, Out: out})
	if errors.Is(err, service.ErrNeedsElevation) {
		return withCode(exitFailure, err)
	}

	return err
}

// requireInstalled stops a macOS start/restart early, with the command to
// run, when the service is not installed in the selected scope: launchd only
// answers "Bootstrap failed: 5: Input/output error". systemd and the Windows
// SCM already name the missing service.
func (s *serviceCtx) requireInstalled(ctx context.Context, op service.Op, dry bool) error {
	if dry || runtime.GOOS != "darwin" || (op != service.OpStart && op != service.OpRestart) {
		return nil
	}

	st, err := s.mgr.Status(ctx, service.ExecRunner(), s.spec)
	if err != nil || st.State != service.StateNotInstalled {
		return nil //nolint:nilerr // best effort: the operation reports its own errors
	}

	return withCode(exitNotReady, fmt.Errorf("service %q is not installed in this scope: run `%s` first",
		s.spec.Name, launchdInstallHint(s.userMode, s.spec.RunAs)))
}

// launchdInstallHint is the install command matching the scope of a start.
func launchdInstallHint(userMode bool, runAs string) string {
	if userMode {
		return "baremetal service install"
	}

	return "sudo baremetal service install --daemon --run-as " + cmp.Or(runAs, "<user>") + " --config <path to config.yaml>"
}

func newServiceCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{
		Use:   "service",
		Short: "Install and control the Baremetal OS service",
		Long: `Installs Baremetal as a service that starts automatically:

  Linux    systemd. As root: a system unit running as the unprivileged "baremetal"
           account. As a normal user: a systemd --user unit.
  macOS    launchd. By default a LaunchAgent in your login session (required for
           Xcode, the Simulator and the login keychain). --daemon installs a
           LaunchDaemon instead; daemons cannot run every Xcode workload.
  Windows  Service Control Manager, running as the unprivileged virtual account
           "NT SERVICE\baremetal". Windows services have no interactive desktop.

Nothing is ever elevated silently: when root or Administrator rights are needed
the command says exactly why and stops. Use --dry-run to see every change first.`,
	}

	for _, op := range []service.Op{service.OpInstall, service.OpUninstall, service.OpStart, service.OpStop, service.OpRestart} {
		c.AddCommand(newServiceOpCmd(gf, op))
	}

	c.AddCommand(newServiceStatusCmd(gf))

	return c
}

func newServiceOpCmd(gf *globalFlags, op service.Op) *cobra.Command {
	var f scopeFlags

	short := map[service.Op]string{
		service.OpInstall:   "Install (or update in place) the service, enabled for automatic start",
		service.OpUninstall: "Stop and remove the service (project-owned files only)",
		service.OpStart:     "Start the service",
		service.OpStop:      "Stop the service gracefully",
		service.OpRestart:   "Restart the service",
	}[op]

	c := &cobra.Command{
		Use:   string(op),
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sc, _, err := newServiceCtx(gf, f)
			if err != nil {
				return err
			}

			if err := sc.requireInstalled(cmd.Context(), op, f.dryRun); err != nil {
				return err
			}

			if err := sc.run(cmd.Context(), op, f.dryRun, cmd.OutOrStdout()); err != nil {
				return err
			}

			if !f.dryRun {
				fmt.Fprintf(cmd.OutOrStdout(), "service %s: %s done\n", sc.spec.Name, op)

				if op == service.OpInstall {
					fmt.Fprintln(cmd.OutOrStdout(), "start it with: baremetal service start")
					fmt.Fprint(cmd.OutOrStdout(), macServiceNote(runtime.GOOS, sc.userMode, serviceOptions().Username))
				}
			}

			return nil
		},
	}

	f.bind(c)

	return c
}

func newServiceStatusCmd(gf *globalFlags) *cobra.Command {
	var f scopeFlags

	c := &cobra.Command{
		Use:   "status",
		Short: "Show the OS service state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sc, _, err := newServiceCtx(gf, f)
			if err != nil {
				return err
			}

			st, err := sc.mgr.Status(cmd.Context(), service.ExecRunner(), sc.spec)
			if err != nil {
				return withCode(exitFailure, err)
			}

			if gf.json {
				return printJSON(cmd.OutOrStdout(), map[string]any{
					"backend": sc.mgr.Kind(), "name": sc.spec.Name, "state": st.State, "installed": st.Installed,
					"enabled": st.Enabled, "pid": st.PID, "user_scope": sc.userMode, "detail": st.Detail,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s service %q: %s", sc.mgr.Kind(), sc.spec.Name, st.State)

			if st.PID > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), " (pid %d)", st.PID)
			}

			if st.Installed {
				fmt.Fprintf(cmd.OutOrStdout(), ", autostart=%t", st.Enabled)
			}

			fmt.Fprintln(cmd.OutOrStdout())

			if st.Detail != "" && st.State != service.StateRunning {
				fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", st.Detail)
			}

			if st.State == service.StateNotInstalled {
				return withCode(exitNotReady, errors.New("service is not installed: run `baremetal service install`"))
			}

			return nil
		},
	}

	f.bind(c)
	c.Flags().BoolVar(&gf.json, "json", false, "output JSON")

	return c
}

// installServiceFor installs (and optionally starts) the service for init.
func installServiceFor(ctx context.Context, _ *globalFlags, f scopeFlags, cfg *config.Config, cfgPath string, start bool, out io.Writer) error {
	um, err := resolveUserMode(runtime.GOOS, isElevated(), f)
	if err != nil {
		return err
	}

	mgr, err := service.New(runtime.GOOS, serviceOptions())
	if err != nil {
		return err
	}

	sp, err := buildServiceSpec(f, um, cfgPath, cfg.DataDir, cfg.Runner.StopGrace.Std())
	if err != nil {
		return err
	}

	ops := []service.Op{service.OpInstall}
	if start {
		ops = append(ops, service.OpRestart)
	}

	for _, op := range ops {
		acts, err := mgr.Plan(op, sp)
		if err != nil {
			return err
		}

		if err := service.Apply(ctx, acts, service.ApplyOptions{Elevated: isElevated(), DryRun: f.dryRun, Out: out}); err != nil {
			if errors.Is(err, service.ErrNeedsElevation) {
				return fmt.Errorf("%w\nRe-run with elevated rights, or install a per-user service with --user, or skip it with --no-service", err)
			}

			return err
		}
	}

	if !f.dryRun {
		if note := macServiceNote(runtime.GOOS, um, serviceOptions().Username); note != "" {
			fmt.Fprint(out, note)
		}
	}

	return nil
}

// macServiceNote explains, after a macOS install, how the chosen launchd mode
// behaves: a LaunchAgent lives in the user's login session (what Xcode needs),
// a LaunchDaemon does not.
func macServiceNote(goos string, userMode bool, username string) string {
	if goos != "darwin" {
		return ""
	}

	if userMode {
		return fmt.Sprintf("\nmacOS: Baremetal runs in the login session of %[1]s, as Xcode, XCTest and the Simulator require.\n"+
			"To start it at boot, turn on automatic login for %[1]s (System Settings > Users & Groups).\n", cmp.Or(username, "this user"))
	}

	return "\nWarning: a LaunchDaemon runs outside any login session: XCTest (\"com.apple.testmanagerd.control ... lookup error 3\"),\n" +
		"the Simulator and the login keychain do not work in its jobs. For Xcode jobs, install the default LaunchAgent\n" +
		"(`baremetal service install`, without sudo) and turn on automatic login for that user.\n"
}

// configSetsDataDir reports whether the configuration file names data_dir
// explicitly (otherwise it depends on the user who reads it).
func configSetsDataDir(path string) bool {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-chosen config path
	if err != nil {
		return false
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false
	}

	v, ok := doc["data_dir"].(string)

	return ok && v != ""
}
