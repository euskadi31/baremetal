package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/observability"
	"github.com/euskadi31/baremetal/internal/runner"
)

func init() { extraCommands = append(extraCommands, newInitCmd) }

// promptAdapter exposes the CLI prompter to the app layer.
type promptAdapter struct{ p *prompter }

func (a promptAdapter) Ask(q, def string) (string, error)        { return a.p.ask(q, def) }
func (a promptAdapter) Confirm(q string, def bool) (bool, error) { return a.p.confirm(q, def) }
func (a promptAdapter) Secret(q string) (string, error)          { return a.p.secret(q) }

// defaultInitDataDir chooses where state lives: a system service needs a
// location its unprivileged account can own.
func defaultInitDataDir(goos string, elevated, noService, userScope bool, getenv func(string) string) string {
	if v := getenv("BAREMETAL_DATA_DIR"); v != "" {
		return v
	}

	if !noService && !userScope {
		switch {
		case goos == "linux" && elevated:
			return "/var/lib/baremetal"
		case goos == "windows":
			if pd := getenv("ProgramData"); pd != "" {
				return filepath.Join(pd, "Baremetal")
			}
		}
	}

	return config.DefaultDataDir()
}

func newInitCmd(gf *globalFlags) *cobra.Command {
	var (
		o  app.InitOptions
		sf scopeFlags
	)

	c := &cobra.Command{
		Use:   "init",
		Short: "Set up Baremetal on this machine and connect it to GitHub",
		Long: `Interactive (or --yes) setup wizard. It:

  1. detects this machine (OS, architecture, resources) and available executors
  2. obtains and verifies GitHub credentials (a token is never written to the YAML)
  3. creates or reuses the runner scale set (idempotent)
  4. downloads and checksum-verifies the official GitHub Actions runner
  5. writes the configuration and installs/starts the OS service
  6. waits for the connection to GitHub and prints the exact runs-on value

A repository URL registers repository-scoped runners; an organization URL registers
organization-wide runners. Running init again is safe: the existing configuration for
the same target is kept and nothing is duplicated.

Several organizations can share the same machines: run init for the first one,
then add the others with --add (the pools serve every target and share capacity).

Examples:
  baremetal init --github https://github.com/my-org/my-repo
  baremetal init --github https://github.com/my-org --token-file ~/token --yes
  baremetal init --add --github https://github.com/other-org --token-file ~/other-token`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInit(cmd, gf, &o, &sf)
		},
	}

	fl := c.Flags()
	fl.StringVar(&o.GitHubURL, "github", "", "repository (https://github.com/<owner>/<repo>) or organization (https://github.com/<org>) URL")
	fl.BoolVarP(&o.Yes, "yes", "y", false, "non-interactive: accept defaults, fail instead of asking")
	fl.StringVar(&o.TokenFile, "token-file", "", "read the GitHub token from this file (referenced, not copied)")
	fl.StringVar(&o.TokenEnv, "token-env", "", "read the GitHub token from this environment variable at runtime")
	fl.StringVar(&o.AppClientID, "app-client-id", "", "GitHub App client ID")
	fl.Int64Var(&o.AppInstallationID, "app-installation-id", 0, "GitHub App installation ID")
	fl.StringVar(&o.AppPrivateKeyFile, "app-private-key-file", "", "GitHub App private key (PEM file)")
	fl.StringVar(&o.PoolName, "pool-name", "", "pool / scale set name, also the runs-on value (default baremetal-<os>)")
	fl.StringVar(&o.Executor, "executor", "", "executor: native, user or container (default: container on Linux when a runtime exists, else native)")
	fl.IntVar(&o.MaxRunners, "max-runners", 0, "how many jobs this machine accepts at once (node.max_runners; default: as many as its resources allow)")
	fl.BoolVar(&o.AllowNativePublic, "allow-native-public-repo", false, "acknowledge the risk of running a native executor for a PUBLIC repository")
	fl.BoolVar(&o.NoService, "no-service", false, "do not install an OS service")
	fl.BoolVar(&o.NoStart, "no-start", false, "install the service but do not start it")
	fl.StringVar(&o.DataDir, "data-dir", "", "data directory (default depends on the OS and service scope)")
	fl.BoolVar(&o.Force, "force", false, "replace an existing configuration (the old file is kept as .bak)")
	fl.BoolVar(&o.Add, "add", false, "serve this organization or repository too, with the existing pools and machines (several targets)")
	sf.bind(c)

	return c
}

func runInit(cmd *cobra.Command, gf *globalFlags, o *app.InitOptions, sf *scopeFlags) error {
	out := cmd.ErrOrStderr()
	pr := newPrompter(cmd, o.Yes)

	if o.GitHubURL == "" {
		v, err := pr.ask("GitHub repository or organization URL (https://github.com/<owner>[/<repo>])", "")
		if err != nil {
			return withCode(exitConfig, errors.New("--github is required (e.g. --github https://github.com/<owner>/<repo>)"))
		}

		o.GitHubURL = v
	}

	userScope := sf.user || (runtime.GOOS == "darwin" && !sf.daemon && !sf.system) || (runtime.GOOS == "linux" && !isElevated() && !sf.system)
	if o.DataDir == "" {
		o.DataDir = defaultInitDataDir(runtime.GOOS, isElevated(), o.NoService, userScope, os.Getenv)
	}

	if gf.configPath != "" {
		o.ConfigPath = gf.configPath
	}

	bi := buildInfo()
	red := observability.NewRedactor()

	deps := app.InitDeps{
		Out: out, Prompt: promptAdapter{pr}, GOOS: runtime.GOOS, Getenv: os.Getenv, Now: time.Now,
		ExecutorChecks: app.DefaultExecutorChecks,
		GHCLIToken:     app.GHCLIToken,
		NewGitHub: func(cfg *config.Config, token string) (app.InitGitHub, error) {
			// Verify with the token we were given even if it is not stored yet.
			tmp := *cfg
			if token != "" {
				tmp.GitHub.Auth.TokenEnv = "BAREMETAL_INIT_TOKEN"

				_ = os.Setenv("BAREMETAL_INIT_TOKEN", token)
			}

			return app.GitHubClient(&tmp, bi, nilLogger(), red)
		},
		Visibility: func(ctx context.Context, token string, t config.Target) (github.Visibility, error) {
			return github.RepoVisibility(ctx, nil, "", token, t.Owner, t.Repo)
		},
		Dist: func(cfg *config.Config) app.DistEnsurer { return runner.NewCache(cfg.Runner.CacheDir) },
		InstallService: func(ctx context.Context, cfg *config.Config, cfgPath string, start bool) error {
			return installServiceFor(ctx, gf, *sf, cfg, cfgPath, start, out)
		},
		WaitConnected: func(ctx context.Context, cfg *config.Config) error {
			return app.WaitForController(ctx, cfg, 60*time.Second, time.Second)
		},
	}

	_, err := app.RunInit(cmd.Context(), deps, *o)
	if err != nil {
		code := exitFailure

		switch {
		case errors.Is(err, github.ErrAuth):
			code = exitAuth
		case isConfigProblem(err):
			code = exitConfig
		}

		return withCode(code, red.RedactErr(err))
	}

	return nil
}

func isConfigProblem(err error) bool {
	var ve *config.ValidationError

	return errors.As(err, &ve)
}
