package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/secrets"
	"github.com/euskadi31/baremetal/internal/storage"
)

// DefaultContainerImage is the official runner image used by container pools.
const DefaultContainerImage = "ghcr.io/actions/actions-runner:latest"

// InitOptions are the user's choices (flags). Zero values mean "decide for me".
type InitOptions struct {
	GitHubURL  string
	DataDir    string
	ConfigPath string
	PoolName   string
	Executor   string
	MaxRunners int

	TokenFile         string
	TokenEnv          string
	AppClientID       string
	AppInstallationID int64
	AppPrivateKeyFile string

	AllowNativePublic bool
	// Add serves GitHubURL in addition to the targets of an existing
	// configuration, with the same pools and machines.
	Add       bool
	NoService bool
	NoStart   bool
	Force     bool
	Yes       bool
}

// InitPrompter asks the user questions. With --yes the implementation answers
// with defaults or fails; it must never block.
type InitPrompter interface {
	Ask(question, def string) (string, error)
	Confirm(question string, def bool) (bool, error)
	Secret(question string) (string, error)
}

// InitGitHub is the GitHub surface init needs; *github.Client satisfies it.
type InitGitHub interface {
	Check(ctx context.Context, scaleSetNames []string) error
	EnsureScaleSet(ctx context.Context, name string, labels []string) (github.ScaleSet, error)
}

// DistEnsurer downloads and verifies the official runner distribution.
type DistEnsurer interface {
	Ensure(ctx context.Context, goos, goarch, tag string) (*runner.Distribution, error)
}

// InitDeps are the injectable side effects of init.
type InitDeps struct {
	Out    io.Writer
	Prompt InitPrompter
	GOOS   string
	Getenv func(string) string
	Now    func() time.Time

	Host           func(dir string) (resources.Host, error)
	ExecutorChecks func(ctx context.Context, cfg *config.Config) map[string]error
	GHCLIToken     func(ctx context.Context) (string, error)
	NewGitHub      func(cfg *config.Config, token string) (InitGitHub, error)
	Visibility     func(ctx context.Context, token string, t config.Target) (github.Visibility, error)
	Dist           func(cfg *config.Config) DistEnsurer
	// InstallService installs (and starts, when start is true) the OS service.
	InstallService func(ctx context.Context, cfg *config.Config, configPath string, start bool) error
	WaitConnected  func(ctx context.Context, cfg *config.Config) error
}

// InitResult describes what init did.
type InitResult struct {
	Config           *config.Config
	ConfigPath       string
	ConfigWritten    bool
	ConfigKept       bool
	TokenSaved       bool
	RunsOn           []string
	ServiceInstalled bool
	Connected        bool
	Notes            []string
}

// ---- pure core ----

// ConfigInputs is everything BuildInitConfig needs; no I/O.
type ConfigInputs struct {
	Target     config.Target
	DataDir    string
	GOOS       string
	Host       resources.Host
	Executors  map[string]error // nil error = available; absent = not built
	PoolName   string
	Executor   string
	MaxRunners int
	Auth       config.AuthConfig
	// AllowNativePublic records the public-repository acknowledgment.
	AllowNativePublic bool
}

// ChooseExecutor picks the executor for the generated pool. An explicit request
// is honored or rejected with the reason; there is no silent fallback to a
// weaker isolation level. Automatic selection prefers an OCI container on
// Linux when a runtime is usable, else native with an explanation.
func ChooseExecutor(goos, requested string, avail map[string]error) (name, note string, err error) {
	if requested != "" {
		switch requested {
		case config.ExecNative, config.ExecUser, config.ExecContainer:
		case "sandbox", "microvm", "vm":
			return "", "", fmt.Errorf("executor %q is reserved for a future release and is not implemented; use native, user or container", requested)
		default:
			return "", "", fmt.Errorf("unknown executor %q; choose native, user or container", requested)
		}

		e, built := avail[requested]
		if !built {
			return "", "", fmt.Errorf("executor %q is not available in this build of baremetal", requested)
		}

		if e != nil {
			return "", "", fmt.Errorf("executor %q cannot be used on this machine: %w", requested, e)
		}

		return requested, "", nil
	}

	if goos == "linux" {
		if e, built := avail[config.ExecContainer]; built && e == nil {
			return config.ExecContainer, "A usable OCI runtime was found: jobs run in unprivileged containers.", nil
		}
	}

	if e, built := avail[config.ExecNative]; !built || e != nil {
		return "", "", fmt.Errorf("no usable executor on this machine (native: %w)", e)
	}

	if goos == "linux" {
		note = "No OCI runtime (Docker/Podman) is configured, so jobs will run as native processes. That is not a security sandbox: use it for trusted workloads only (see docs/executors.md)."
	}

	return config.ExecNative, note, nil
}

// PoolNameFor is the default pool (and `runs-on` label) for a platform.
func PoolNameFor(goos string) string {
	if goos == "darwin" {
		return "baremetal-macos"
	}

	return "baremetal-" + goos
}

// BuildInitConfig turns inputs into a validated configuration. Pure.
func BuildInitConfig(in ConfigInputs) (*config.Config, []string, error) {
	execName, note, err := ChooseExecutor(in.GOOS, in.Executor, in.Executors)
	if err != nil {
		return nil, nil, err
	}

	var notes []string
	if note != "" {
		notes = append(notes, note)
	}

	name := in.PoolName
	if name == "" {
		name = PoolNameFor(in.GOOS)
	}

	pool := config.DefaultPoolFor(in.Host, name, execName)

	if in.Host.OS == "darwin" && in.MaxRunners == 0 {
		notes = append(notes, "macOS: each runner reserves most of the machine (Xcode builds and simulators are heavy), "+
			"so this machine runs one job at a time. To run more, lower pools[0].runner; node.max_runners caps how many it accepts.")
	}

	cfg := &config.Config{
		Version: config.CurrentVersion, Mode: config.ModeStandalone, DataDir: in.DataDir,
		GitHub: config.GitHubConfig{URL: in.Target.URL, Auth: in.Auth},
		Pools:  []config.Pool{pool},
	}

	// Each machine decides how many jobs it accepts at once: --max-runners is
	// this node's limit, not a pool's.
	cfg.Node.MaxRunners = max(in.MaxRunners, 0)

	if execName == config.ExecContainer {
		cfg.Executors.Container.Image = DefaultContainerImage
	}

	cfg.Security.AllowNativeOnPublicRepo = in.AllowNativePublic

	if in.Host.OS == "darwin" {
		// launchd starts services with a minimal PATH; make common tool locations visible to jobs.
		cfg.Executors.Native.ExtraPath = []string{"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin"}
	}

	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}

	return cfg, notes, nil
}

// WorkflowSnippet is the example workflow shown at the end of init.
func WorkflowSnippet(runsOn string) string {
	return fmt.Sprintf(`name: baremetal-hello
on: [push, workflow_dispatch]
jobs:
  hello:
    runs-on: %s
    steps:
      - run: echo "Hello from ${{ runner.name }} (${{ runner.os }}/${{ runner.arch }})"
`, runsOn)
}

// PermissionGuidance explains which credentials work for the target scope.
// The fine-grained link opens GitHub's token form already filled in (name,
// resource owner, expiry and the one permission needed), using the URL
// parameters GitHub documents for fine-grained tokens ("Pre-filling
// fine-grained personal access token details using URL parameters"). Classic
// tokens have no documented pre-fill parameters, so that link is plain.
func PermissionGuidance(t config.Target) string {
	if t.Scope == config.ScopeOrganization {
		return fmt.Sprintf(`Create a personal access token for the organization %q.
  Recommended, fine-grained, pre-filled (resource owner %s, "Self-hosted runners: Read and write"; choose a name):
    %s
  Or a classic token with scope "admin:org": https://github.com/settings/tokens/new
For stronger security use a GitHub App instead (see docs/github-authentication.md).`, t.Owner, t.Owner, TokenURL(t))
	}

	return fmt.Sprintf(`Create a personal access token for %s.
  Recommended, fine-grained, pre-filled (resource owner %s, "Administration: Read and write"; choose a name):
    %s
    then, under "Repository access", choose "Only select repositories" and pick %s.
  Or a classic token with scope "repo": https://github.com/settings/tokens/new
For stronger security use a GitHub App instead (see docs/github-authentication.md).`, t.Slug(), t.Owner, TokenURL(t), t.Repo)
}

// TokenURL returns GitHub's fine-grained token form pre-filled for t: the
// resource owner, the expiry and the permission. The name is left for the user
// to choose and the description is generic: nothing identifying is suggested.
// Repository selection cannot be pre-filled (no documented parameter).
func TokenURL(t config.Target) string {
	q := url.Values{}
	q.Set("description", "Registers self-hosted GitHub Actions runners (Baremetal)")
	q.Set("target_name", t.Owner) // required for organization permissions
	q.Set("expires_in", "366")    // the maximum; an organization policy may lower it

	if t.Scope == config.ScopeOrganization {
		q.Set("organization_self_hosted_runners", "write")
	} else {
		q.Set("administration", "write")
	}

	return "https://github.com/settings/personal-access-tokens/new?" + q.Encode()
}

// PublicRepoWarning is printed when a native executor would serve a public repository.
const PublicRepoWarning = `WARNING: this repository is PUBLIC. Anyone can open a pull request, and workflow code
from pull requests runs on your machine. With the native/user executor that code can
read your files and reach your LAN: native mode is NOT a security sandbox.
Recommended GitHub settings (Settings > Actions > General):
  - "Fork pull request workflows from outside collaborators": Require approval for all outside collaborators
  - Do not use these runners for pull_request_target or untrusted forks
  - Prefer the container executor on Linux, or restrict this runner group to private repositories`

// ---- orchestration ----

type creds struct {
	auth      config.AuthConfig
	token     string // value used for verification (empty for GitHub App)
	saveToken bool   // persist token into auth.TokenFile
	source    string
}

func (d *InitDeps) printf(format string, a ...any) {
	if d.Out != nil {
		fmt.Fprintf(d.Out, format, a...)
	}
}

// ErrAborted is returned when the user declines a required confirmation.
var ErrAborted = errors.New("aborted")

// RunInit performs the whole initialization. It is idempotent: re-running
// reuses the stored token, keeps an existing configuration for the same
// target, and never duplicates scale sets or services.
func RunInit(ctx context.Context, d InitDeps, o InitOptions) (*InitResult, error) {
	target, err := config.ParseGitHubURL(o.GitHubURL)
	if err != nil {
		return nil, err
	}

	if d.GOOS == "" {
		d.GOOS = runtime.GOOS
	}

	res := &InitResult{}

	d.printf("Baremetal setup for %s (%s scope)\n\n", target.Slug(), target.Scope)

	if target.Scope == config.ScopeOrganization {
		d.printf("Organization scope: runners will be registered for the whole organization %q.\n"+
			"They are usable by every repository the runner group allows. Use a repository URL for repository scope.\n\n", target.Owner)
	}

	// 1. Host and executors.
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", o.DataDir, err)
	}

	hostFn := d.Host
	if hostFn == nil {
		hostFn = resources.DetectHost
	}

	host, err := hostFn(o.DataDir)
	if err != nil {
		return nil, fmt.Errorf("detect host: %w", err)
	}

	d.printf("Host: %s/%s, %d CPUs, %s memory, %s free disk\n", host.OS, host.Arch, host.CPUs, host.Memory.Human(), host.DiskFree.Human())

	probe := &config.Config{DataDir: o.DataDir}
	probe.ApplyDefaults()

	checks := map[string]error{}
	if d.ExecutorChecks != nil {
		checks = d.ExecutorChecks(ctx, probe)
	}

	// 2. Existing configuration.
	cfgPath := o.ConfigPath
	if cfgPath == "" {
		cfgPath = filepath.Join(o.DataDir, "config.yaml")
	}

	res.ConfigPath = cfgPath

	existing, existingErr := loadExisting(cfgPath)
	keepExisting, addTarget := false, false

	// existingView is the existing configuration seen through this target
	// (one entry of a multi-target configuration), when it already serves it.
	var existingView *config.Config

	if o.Add && existing == nil {
		if existingErr != nil {
			return nil, fmt.Errorf("--add extends the configuration at %s, which is unreadable: %w", cfgPath, existingErr)
		}

		return nil, fmt.Errorf("--add extends an existing configuration, but none was found at %s; run init without --add first", cfgPath)
	}

	if existing != nil {
		match, same := findTarget(existing, target)
		if same {
			existingView = existing.ForTarget(match)
		}

		switch {
		case same && !o.Force:
			keepExisting = true

			d.printf("An existing configuration for %s was found at %s; keeping it (use --force to regenerate).\n", target.Slug(), cfgPath)
		case o.Force:
		case existing.Mode == config.ModeAgent:
			return nil, fmt.Errorf("%s is an agent configuration: agents hold no GitHub credentials. Add organizations on the controller with `baremetal init --add --github %s`", cfgPath, target.URL)
		case o.Add:
			addTarget = true
		case o.Yes:
			return nil, fmt.Errorf("%w: existing configuration at %s targets a different GitHub URL (%s); re-run with --add to serve %s as well, or with --force to replace it",
				ErrAborted, cfgPath, configuredURLs(existing), target.URL)
		default:
			add, err := d.Prompt.Confirm(fmt.Sprintf("%s already configures %s. Add %s as another target, served by the same pools and machines?", cfgPath, configuredURLs(existing), target.URL), true)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrAborted, err)
			}

			if add {
				addTarget = true

				break
			}

			ok, err := d.Prompt.Confirm(fmt.Sprintf("Replace the configuration with one for %s only? (the old file is kept as .bak)", target.URL), false)
			if err != nil || !ok {
				return nil, fmt.Errorf("%w: existing configuration at %s targets a different GitHub URL; re-run with --add to serve both, or --force to replace it", ErrAborted, cfgPath)
			}
		}
	} else if existingErr != nil && !o.Force {
		return nil, fmt.Errorf("existing configuration at %s is unreadable (%w); fix it or re-run with --force to replace it", cfgPath, existingErr)
	}

	if addTarget {
		return d.addTarget(ctx, o, existing, target, cfgPath, res)
	}

	// 3. Credentials.
	cr, err := resolveCredentials(ctx, &d, o, existingView, keepExisting, target, filepath.Join(o.DataDir, "secrets", "github-token"))
	if err != nil {
		return nil, err
	}

	// 4. Configuration.
	var cfg *config.Config

	if keepExisting {
		cfg = existing
		cfg.ApplyDefaults()

		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("existing configuration is invalid: %w (fix it, or re-run with --force)", err)
		}

		res.ConfigKept = true
	} else {
		cfg, res.Notes, err = BuildInitConfig(ConfigInputs{
			Target: target, DataDir: o.DataDir, GOOS: d.GOOS, Host: host, Executors: checks,
			PoolName: o.PoolName, Executor: o.Executor, MaxRunners: o.MaxRunners, Auth: cr.auth, AllowNativePublic: o.AllowNativePublic,
		})
		if err != nil {
			return nil, err
		}
	}

	for _, n := range res.Notes {
		d.printf("Note: %s\n", n)
	}

	res.Config = cfg

	// vcfg is the single-target view of this target (cfg itself unless the
	// kept configuration serves several targets).
	vcfg := cfg
	if m, ok := findTarget(cfg, target); ok && cfg.MultiTarget() {
		vcfg = cfg.ForTarget(m)
	}

	// 5. Verify GitHub access with read-only calls, then public-repo safety.
	var gh InitGitHub
	if d.NewGitHub != nil {
		if gh, err = d.NewGitHub(vcfg, cr.token); err != nil {
			return nil, fmt.Errorf("create GitHub client: %w", err)
		}

		names := poolNames(vcfg)

		d.printf("Verifying GitHub credentials and permissions...\n")

		if err := gh.Check(ctx, names); err != nil {
			if errors.Is(err, github.ErrAuth) {
				return nil, fmt.Errorf("%w\n\nGitHub rejected the credentials or they lack permission.\n%s", err, PermissionGuidance(target))
			}

			return nil, fmt.Errorf("verify GitHub access: %w", err)
		}
	}

	if err := d.publicRepoGate(ctx, o, vcfg, target, cr.token); err != nil {
		return nil, err
	}

	cfg.Security.AllowNativeOnPublicRepo = cfg.Security.AllowNativeOnPublicRepo || vcfg.Security.AllowNativeOnPublicRepo

	// 6. Scale sets, idempotently.
	if gh != nil {
		for _, p := range vcfg.Pools {
			ss, err := gh.EnsureScaleSet(ctx, p.Name, p.Labels)
			if err != nil {
				return nil, fmt.Errorf("register scale set %q: %w", p.Name, err)
			}

			d.printf("Scale set %q ready (id %d).\n", ss.Name, ss.ID)
		}
	}

	// 7. Official runner.
	if d.Dist != nil {
		d.printf("Downloading and verifying the official GitHub Actions runner (%s)...\n", cfg.Runner.Version)

		dist, err := d.Dist(cfg).Ensure(ctx, host.OS, host.Arch, cfg.Runner.Version)
		if err != nil {
			return nil, fmt.Errorf("obtain the runner distribution: %w", err)
		}

		d.printf("Runner %s ready (SHA-256 verified).\n", dist.Tag)
	}

	// 8. Persist: token first (the config only references it), then the config.
	if cr.saveToken {
		if err := secrets.Save(vcfg.GitHub.Auth.TokenFile, cr.token); err != nil {
			return nil, fmt.Errorf("store token: %w", err)
		}

		res.TokenSaved = true

		d.printf("Token stored in %s (permissions 0600).\n", vcfg.GitHub.Auth.TokenFile)
	}

	if !keepExisting {
		if err := writeConfig(cfgPath, cfg, existing != nil || existingErr != nil); err != nil {
			return nil, err
		}

		res.ConfigWritten = true

		d.printf("Configuration written to %s\n", cfgPath)
	}

	for _, p := range vcfg.Pools {
		res.RunsOn = append(res.RunsOn, p.Labels[0])
	}

	// 9. Service.
	if err := d.finishService(ctx, o, cfg, cfgPath, res); err != nil {
		return nil, err
	}

	d.printSummary(res)

	return res, nil
}

// finishService installs (or reinstalls) and starts the OS service so the
// running controller picks up the configuration, then waits for GitHub.
func (d *InitDeps) finishService(ctx context.Context, o InitOptions, cfg *config.Config, cfgPath string, res *InitResult) error {
	switch {
	case o.NoService:
		d.printf("\nSkipping service installation (--no-service). Start Baremetal in the foreground with:\n  baremetal run --config %s\n", cfgPath)
	case d.InstallService == nil:
	default:
		if err := d.InstallService(ctx, cfg, cfgPath, !o.NoStart); err != nil {
			return fmt.Errorf("install service: %w", err)
		}

		res.ServiceInstalled = true

		if o.NoStart {
			d.printf("Service installed but not started (--no-start).\n")
		} else if d.WaitConnected != nil {
			d.printf("Service started; waiting for Baremetal to connect to GitHub...\n")

			if err := d.WaitConnected(ctx, cfg); err != nil {
				d.printf("Warning: %v\nCheck `baremetal status` and `baremetal logs`.\n", err)
			} else {
				res.Connected = true

				d.printf("Connected to GitHub.\n")
			}
		}
	}

	return nil
}

func (d *InitDeps) printSummary(res *InitResult) {
	d.printf("\nAll set. Use this in a workflow:\n\n")

	for _, r := range res.RunsOn {
		d.printf("    runs-on: %s\n", r)
	}

	d.printf("\nFor example, save as .github/workflows/baremetal-hello.yml:\n\n")

	for _, l := range strings.Split(strings.TrimRight(WorkflowSnippet(res.RunsOn[0]), "\n"), "\n") {
		d.printf("    %s\n", l)
	}

	d.printf("\nPush it (or run it from the Actions tab / `gh workflow run baremetal-hello.yml`), then watch it with `baremetal status`.\n")
}

func poolNames(cfg *config.Config) []string {
	out := make([]string, 0, len(cfg.Pools))
	for _, p := range cfg.Pools {
		out = append(out, p.Name)
	}

	return out
}

func loadExisting(path string) (*config.Config, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, nil //nolint:nilerr // absent file means a fresh install
	}

	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

// publicRepoGate enforces the explicit acknowledgment for non-isolated
// executors on public repositories.
func (d *InitDeps) publicRepoGate(ctx context.Context, o InitOptions, cfg *config.Config, t config.Target, token string) error {
	needs := false

	for _, p := range cfg.Pools {
		if p.Executor == config.ExecNative || p.Executor == config.ExecUser {
			needs = true
		}
	}

	if !needs || t.Scope != config.ScopeRepository || d.Visibility == nil {
		return nil
	}

	vis := github.VisibilityUnknown

	if token != "" {
		v, err := d.Visibility(ctx, token, t)
		if err != nil {
			d.printf("Note: could not determine whether %s is public (%v).\n", t.Slug(), err)
		}

		vis = v
	} else {
		d.printf("Note: repository visibility cannot be checked with GitHub App credentials. If %s is public, read docs/executors.md before using native runners.\n", t.Slug())
	}

	if vis != github.VisibilityPublic {
		return nil
	}

	d.printf("\n%s\n\n", PublicRepoWarning)

	if cfg.Security.AllowNativeOnPublicRepo || o.AllowNativePublic {
		cfg.Security.AllowNativeOnPublicRepo = true

		d.printf("Proceeding because --allow-native-public-repo (or the existing configuration) acknowledges this risk.\n")

		return nil
	}

	if o.Yes {
		return fmt.Errorf("%w: %s is public and the selected executor is not isolated; re-run with --allow-native-public-repo to acknowledge, or use --executor container (Linux)", ErrAborted, t.Slug())
	}

	typed, err := d.Prompt.Ask(fmt.Sprintf("To proceed anyway, type the repository name %q", t.Slug()), "")
	if err != nil || strings.TrimSpace(typed) != t.Slug() {
		return fmt.Errorf("%w: public repository not acknowledged", ErrAborted)
	}

	cfg.Security.AllowNativeOnPublicRepo = true

	return nil
}

func writeConfig(path string, cfg *config.Config, backup bool) error {
	data, err := cfg.Marshal()
	if err != nil {
		return err
	}

	if backup {
		if old, err := os.ReadFile(path); err == nil { //nolint:gosec // G304/G703: operator-chosen config path, read to make a backup
			if err := os.WriteFile(path+".bak", old, 0o600); err != nil { //nolint:gosec // G703: operator-chosen config path; writing its own backup
				return fmt.Errorf("back up existing configuration: %w", err)
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name()) //nolint:errcheck // cleanup of the temp file

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmp.Name(), 0o600); err != nil {
			return err
		}
	}

	return os.Rename(tmp.Name(), path)
}

// resolveCredentials finds credentials for t. defFile is where a token that
// has to be stored goes (each additional target gets its own file).
func resolveCredentials(ctx context.Context, d *InitDeps, o InitOptions, existing *config.Config, keep bool, t config.Target, defFile string) (creds, error) {
	pat := func(token, source string, auth config.AuthConfig, save bool) creds {
		auth.Type = "pat"

		return creds{auth: auth, token: token, saveToken: save, source: source}
	}

	switch {
	case o.AppClientID != "" || o.AppInstallationID != 0 || o.AppPrivateKeyFile != "":
		if o.AppClientID == "" || o.AppInstallationID == 0 || o.AppPrivateKeyFile == "" {
			return creds{}, errors.New("GitHub App authentication needs --app-client-id, --app-installation-id and --app-private-key-file together")
		}

		if _, err := secrets.Load("", o.AppPrivateKeyFile); err != nil {
			return creds{}, fmt.Errorf("read GitHub App private key %s: %w", o.AppPrivateKeyFile, err)
		}

		return creds{source: "github app", auth: config.AuthConfig{Type: "app", App: config.GitHubAppAuth{
			ClientID: o.AppClientID, InstallationID: o.AppInstallationID, PrivateKeyFile: o.AppPrivateKeyFile}}}, nil
	case o.TokenEnv != "":
		v := strings.TrimSpace(d.Getenv(o.TokenEnv))
		if v == "" {
			return creds{}, fmt.Errorf("environment variable %s is empty or unset", o.TokenEnv)
		}

		if !o.NoService {
			d.printf("Note: an OS service does not inherit your shell environment, so %s will not be visible to it. Use --token-file, or let init store the token (omit --token-env).\n", o.TokenEnv)
		}

		return pat(v, "env "+o.TokenEnv, config.AuthConfig{TokenEnv: o.TokenEnv, TokenFile: defFile}, false), nil
	case o.TokenFile != "":
		v, err := secrets.Load("", o.TokenFile)
		if err != nil {
			return creds{}, fmt.Errorf("read token file %s: %w", o.TokenFile, err)
		}

		return pat(v, "file "+o.TokenFile, config.AuthConfig{TokenFile: o.TokenFile}, false), nil
	}

	// Reuse what a previous run stored.
	if existing != nil && keep {
		a := existing.GitHub.Auth
		if a.Type == "app" {
			return creds{auth: a, source: "existing configuration"}, nil
		}

		if v, err := secrets.Load(a.TokenEnv, a.TokenFile); err == nil {
			return pat(v, "existing configuration", a, false), nil
		}
	}

	if v, err := secrets.Load("", defFile); err == nil && !o.Force {
		return pat(v, "stored token", config.AuthConfig{TokenFile: defFile}, false), nil
	}

	if v := strings.TrimSpace(d.Getenv("BAREMETAL_GITHUB_TOKEN")); v != "" {
		d.printf("Using the token from $BAREMETAL_GITHUB_TOKEN and storing it in %s.\n", defFile)

		return pat(v, "env BAREMETAL_GITHUB_TOKEN", config.AuthConfig{TokenFile: defFile}, true), nil
	}

	// Offer (never silently copy) the GitHub CLI login.
	if !o.Yes && d.GHCLIToken != nil {
		if tok, err := d.GHCLIToken(ctx); err == nil && tok != "" {
			ok, cerr := d.Prompt.Confirm("A GitHub CLI (`gh`) login was found. Copy its token into Baremetal's private token file? (it needs the permissions below)", false)
			if cerr == nil && ok {
				return pat(tok, "gh cli", config.AuthConfig{TokenFile: defFile}, true), nil
			}
		}
	}

	if o.Yes {
		return creds{}, fmt.Errorf("no GitHub credentials available non-interactively: pass --token-file, --token-env or the --app-* flags, or set BAREMETAL_GITHUB_TOKEN\n\n%s", PermissionGuidance(t))
	}

	d.printf("\nBaremetal needs a GitHub token to register runners.\n%s\n\n", PermissionGuidance(t))

	tok, err := d.Prompt.Secret("Paste the token (input is hidden)")
	if err != nil {
		return creds{}, err
	}

	if tok == "" {
		return creds{}, errors.New("no token provided")
	}

	return pat(tok, "prompt", config.AuthConfig{TokenFile: defFile}, true), nil
}

// ---- default implementations of the injectable pieces ----

// DefaultExecutorChecks runs Check for every executor this build registers.
func DefaultExecutorChecks(ctx context.Context, cfg *config.Config) map[string]error {
	out := map[string]error{}
	for name, ex := range Executors(cfg) {
		out[name] = ex.Check(ctx)
	}

	return out
}

// GHCLIToken returns `gh auth token`, or an error when gh is absent or logged out.
func GHCLIToken(ctx context.Context) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", err
	}

	var out bytes.Buffer

	cmd := exec.CommandContext(ctx, path, "auth", "token") //nolint:gosec // fixed argv
	cmd.Stdout = &out

	if err := cmd.Run(); err != nil {
		return "", err
	}

	return strings.TrimSpace(out.String()), nil
}

// WaitForController polls the status published by the controller until every
// pool reports a GitHub connection, or the timeout elapses.
func WaitForController(ctx context.Context, cfg *config.Config, timeout, every time.Duration) error {
	deadline := time.Now().Add(timeout)

	var last string

	for {
		last = controllerConnState(ctx, cfg)
		if last == "" {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("controller did not connect to GitHub within %s (%s)", timeout, last)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// controllerConnState returns "" when connected, else a reason.
func controllerConnState(ctx context.Context, cfg *config.Config) string {
	if _, err := os.Stat(DBPath(cfg)); err != nil {
		return "no controller state yet"
	}

	s, err := storage.Open(ctx, DBPath(cfg))
	if err != nil {
		return err.Error()
	}
	defer s.Close()

	raw, err := s.GetMeta(ctx, controller.StatusMetaKey)
	if err != nil {
		return "no status published yet"
	}

	st, err := parseStatus(raw)
	if err != nil {
		return err.Error()
	}

	if time.Since(st.UpdatedAt) > 30*time.Second {
		return "status is stale: the controller is not running"
	}

	for _, p := range st.Pools {
		if !p.GitHubConnected {
			if p.GitHubError != "" {
				return p.Name + ": " + p.GitHubError
			}

			return p.Name + ": not connected yet"
		}
	}

	if len(st.Pools) == 0 {
		return "no pools reported"
	}

	return ""
}
