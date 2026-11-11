package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/observability"
	"github.com/euskadi31/baremetal/internal/platform"
	"github.com/euskadi31/baremetal/internal/service"
	"github.com/spf13/cobra"
)

// modeRunners maps operating modes to their entrypoints. Modes are added by
// the files that implement them.
var modeRunners = map[string]func(ctx context.Context, cfg *config.Config, rt *app.Runtime) error{
	config.ModeStandalone: func(ctx context.Context, cfg *config.Config, rt *app.Runtime) error {
		return app.RunStandalone(ctx, cfg, buildInfo(), rt.Log, rt.Redactor)
	},
}

func newRunCmd(gf *globalFlags) *cobra.Command {
	var (
		logFile bool
		mode    string
	)

	c := &cobra.Command{
		Use:   "run",
		Short: "Run Baremetal in the foreground (used by the OS service)",
		Long: `Runs the mode set in the configuration file: standalone (controller and a
local agent in one process), controller, or agent. Stops gracefully on
SIGINT/SIGTERM: local runners are stopped and cleaned up.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runForeground(cmd, gf, mode, logFile)
		},
	}

	c.Flags().BoolVar(&logFile, "log-file", true, "also write logs to <data dir>/logs/baremetal.log (rotated)")
	c.Flags().StringVar(&mode, "mode", "", "override the configured mode (standalone, controller, agent)")

	return c
}

func runForeground(cmd *cobra.Command, gf *globalFlags, mode string, logFile bool) error {
	cfg, err := loadConfig(gf, false)
	if err != nil {
		return err
	}

	if mode != "" {
		cfg.Mode = mode
	}

	if err := cfg.Validate(); err != nil {
		return withCode(exitConfig, err)
	}

	run, ok := modeRunners[cfg.Mode]
	if !ok {
		return withCode(exitConfig, fmt.Errorf("mode %q is not available in this build", cfg.Mode))
	}

	if err := app.EnsureDirs(cfg); err != nil {
		return err
	}

	lock, err := platform.Lock(filepath.Join(cfg.DataDir, "baremetal.lock"))
	if err != nil {
		return withCode(exitFailure, fmt.Errorf("%w (data dir %s)", err, cfg.DataDir))
	}
	defer lock.Unlock() //nolint:errcheck // best effort at exit

	red := observability.NewRedactor()

	var w io.Writer = cmd.ErrOrStderr()

	if logFile {
		rf := &observability.RotatingFile{Path: app.LogPath(cfg), MaxBytes: 10 << 20, Keep: 3}
		defer rf.Close() //nolint:errcheck // best effort at exit

		w = io.MultiWriter(w, rf)
	}

	log, err := observability.NewLogger(w, cfg.Log.Level, cfg.Log.Format, red)
	if err != nil {
		return withCode(exitConfig, err)
	}

	rt := &app.Runtime{Log: log, Redactor: red}

	// Started by the Windows Service Control Manager: report status to it and
	// stop gracefully when the service is stopped.
	if service.IsWindowsService() {
		if err := service.RunWindowsService(service.DefaultName, func(ctx context.Context) error { return run(ctx, cfg, rt) }); err != nil {
			return withCode(authCode(err), red.RedactErr(err))
		}

		return nil
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, rt); err != nil && ctx.Err() == nil {
		return withCode(authCode(err), red.RedactErr(err))
	}

	return nil
}
