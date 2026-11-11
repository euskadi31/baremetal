// Command baremetal turns existing computers into an autoscaling fleet of
// ephemeral GitHub Actions runners.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
)

// Set at build time with -ldflags "-X main.version=...".
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Exit codes are stable and documented in docs/troubleshooting.md.
const (
	exitOK       = 0
	exitFailure  = 1 // general failure
	exitConfig   = 2 // invalid usage or configuration
	exitNotReady = 3 // controller not running / state unavailable
	exitAuth     = 4 // GitHub authentication or permission problem
)

// exitError carries a specific exit code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func withCode(code int, err error) error {
	if err == nil {
		return nil
	}

	return &exitError{code: code, err: err}
}

type globalFlags struct {
	configPath string
	json       bool
}

func buildInfo() app.BuildInfo { return app.BuildInfo{Version: version, Commit: commit, Date: date} }

func newRootCmd() *cobra.Command {
	gf := &globalFlags{}

	root := &cobra.Command{
		Use:   "baremetal",
		Short: "Autoscaling GitHub Actions runners on your own computers",
		Long: `Baremetal turns existing Linux, macOS and Windows machines into an
autoscaling fleet of ephemeral GitHub Actions runners, without Kubernetes.

Each runner is registered just-in-time, executes exactly one job and is then
removed. A single machine runs several jobs concurrently within the resource
limits you configure.

Get started:  baremetal init --github https://github.com/<owner>/<repo>`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVarP(&gf.configPath, "config", "c", "", "path to the configuration file (default: $BAREMETAL_CONFIG or <data dir>/config.yaml)")

	addCommands(root, gf)

	return root
}

// addCommands registers every command. Commands are only registered when they
// perform their advertised operation.
func addCommands(root *cobra.Command, gf *globalFlags) {
	root.AddCommand(
		newVersionCmd(gf),
		newConfigCmd(gf),
		newRunCmd(gf),
		newStatusCmd(gf),
		newNodesCmd(gf),
		newPoolsCmd(gf),
		newRunnersCmd(gf),
		newLogsCmd(gf),
	)

	for _, extra := range extraCommands {
		root.AddCommand(extra(gf))
	}
}

// extraCommands lets feature files register additional commands from init().
var extraCommands []func(*globalFlags) *cobra.Command

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", strings.TrimSpace(err.Error()))

		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}

		os.Exit(exitFailure)
	}
}
