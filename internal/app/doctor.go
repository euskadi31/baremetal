package app

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/secrets"
	"github.com/euskadi31/baremetal/internal/service"
)

// CheckStatus is the outcome of one diagnostic.
type CheckStatus string

// Check statuses.
const (
	StatusOK   CheckStatus = "ok"
	StatusWarn CheckStatus = "warn"
	StatusFail CheckStatus = "fail"
)

// CheckResult is one diagnostic with an actionable fix.
type CheckResult struct {
	Name   string      `json:"name"`
	Status CheckStatus `json:"status"`
	Detail string      `json:"detail"`
	Fix    string      `json:"fix,omitempty"`
}

// DoctorChecker is the GitHub surface doctor needs.
type DoctorChecker interface {
	Check(ctx context.Context, scaleSetNames []string) error
}

// DoctorEnv is everything doctor reads from the outside world, injectable so
// the checks run without real GitHub, Docker or system tools.
type DoctorEnv struct {
	GOOS, GOARCH string
	Cfg          *config.Config
	CfgErr       error
	CfgPath      string

	Elevated bool
	Now      func() time.Time
	Getenv   func(string) string

	// Run executes a command and returns combined output.
	Run      func(ctx context.Context, argv ...string) (string, error)
	LookPath func(string) (string, error)
	// WritableDir checks the directory can be created and written.
	WritableDir func(dir string) error
	DiskFree    func(path string) (resources.Bytes, error)
	ReadDir     func(string) ([]os.DirEntry, error)
	ReadFile    func(string) ([]byte, error)
	Exists      func(string) bool

	// GitHub builds a checker from credentials; nil disables the API check.
	GitHub func(cfg *config.Config) (DoctorChecker, error)
	// Reach tests basic connectivity to the GitHub API.
	Reach func(ctx context.Context) error
	// Dial tests TCP reachability of host:port.
	Dial func(ctx context.Context, addr string) error
	// Executors reports availability per executor name (nil error = usable).
	Executors func(ctx context.Context, cfg *config.Config) map[string]error
	// ServiceStatus reports the OS service state.
	ServiceStatus func(ctx context.Context) (service.Status, error)
}

// RealDoctorEnv builds an environment backed by the real system.
func RealDoctorEnv(cfg *config.Config, cfgErr error, cfgPath string, bi BuildInfo, elevated bool, svc func(context.Context) (service.Status, error)) DoctorEnv {
	return DoctorEnv{
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Cfg: cfg, CfgErr: cfgErr, CfgPath: cfgPath, Elevated: elevated,
		Now: time.Now, Getenv: os.Getenv,
		Run: func(ctx context.Context, argv ...string) (string, error) {
			out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput() //nolint:gosec // fixed diagnostic commands

			return string(out), err
		},
		LookPath: exec.LookPath,
		WritableDir: func(dir string) error {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}

			f, err := os.CreateTemp(dir, ".doctor-*")
			if err != nil {
				return err
			}

			name := f.Name()
			_ = f.Close()

			return os.Remove(name)
		},
		DiskFree: func(p string) (resources.Bytes, error) {
			h, err := resources.DetectHost(p)

			return h.DiskFree, err
		},
		ReadDir:  os.ReadDir,
		ReadFile: os.ReadFile,
		Exists:   func(p string) bool { _, err := os.Stat(p); return err == nil },
		GitHub: func(cfg *config.Config) (DoctorChecker, error) {
			return GitHubClient(cfg, bi, nilLogger(), newRedactor())
		},
		Reach: func(ctx context.Context) error {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, err := d.DialContext(ctx, "tcp", "api.github.com:443")
			if err != nil {
				return err
			}

			return c.Close()
		},
		Dial: func(ctx context.Context, addr string) error {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}

			return c.Close()
		},
		Executors:     DefaultExecutorChecks,
		ServiceStatus: svc,
	}
}

// RunDoctor runs every check and returns the results in a stable order.
func RunDoctor(ctx context.Context, env DoctorEnv) []CheckResult {
	var out []CheckResult

	out = append(out, checkConfig(env)...)

	if env.Cfg == nil {
		// Without a configuration only platform checks are meaningful.
		return append(out, checkPlatform(env)...)
	}

	out = append(out, checkPlatform(env)...)
	out = append(out, checkDataDir(env)...)
	out = append(out, checkGitHub(ctx, env)...)
	out = append(out, checkRunnerDist(env)...)
	out = append(out, checkExecutors(ctx, env)...)
	out = append(out, checkOSSpecific(ctx, env)...)
	out = append(out, checkNetworkSafety(env)...)
	out = append(out, checkPKI(ctx, env)...)
	out = append(out, checkService(ctx, env)...)

	return out
}

// DoctorFailed reports whether any check failed.
func DoctorFailed(rs []CheckResult) bool {
	for _, r := range rs {
		if r.Status == StatusFail {
			return true
		}
	}

	return false
}

func ok(name, detail string) CheckResult {
	return CheckResult{Name: name, Status: StatusOK, Detail: detail}
}
func warn(name, detail, fix string) CheckResult {
	return CheckResult{Name: name, Status: StatusWarn, Detail: detail, Fix: fix}
}
func fail(name, detail, fix string) CheckResult {
	return CheckResult{Name: name, Status: StatusFail, Detail: detail, Fix: fix}
}

func checkConfig(env DoctorEnv) []CheckResult {
	if env.CfgErr != nil {
		if errors.Is(env.CfgErr, os.ErrNotExist) {
			return []CheckResult{fail("configuration", fmt.Sprintf("no configuration file at %s", env.CfgPath), "Run `baremetal init --github https://github.com/<owner>/<repo>`.")}
		}

		return []CheckResult{fail("configuration", env.CfgErr.Error(), "Fix the YAML syntax or unknown keys, then run `baremetal config validate`.")}
	}

	if err := env.Cfg.Validate(); err != nil {
		var ve *config.ValidationError

		detail := err.Error()
		if errors.As(err, &ve) {
			parts := make([]string, 0, len(ve.Issues))
			for _, i := range ve.Issues {
				parts = append(parts, i.String())
			}

			detail = strings.Join(parts, "; ")
		}

		return []CheckResult{fail("configuration", detail, fmt.Sprintf("Edit %s to fix the listed settings, then run `baremetal config validate`.", env.CfgPath))}
	}

	rs := []CheckResult{ok("configuration", fmt.Sprintf("%s is valid (mode %s, %d pool(s))", env.CfgPath, env.Cfg.Mode, len(env.Cfg.Pools)))}

	for _, d := range env.Cfg.Deprecations() {
		rs = append(rs, warn("configuration", d, fmt.Sprintf("Edit %s to remove it.", env.CfgPath)))
	}

	return rs
}

func checkPlatform(env DoctorEnv) []CheckResult {
	if _, err := runner.AssetName(env.GOOS, env.GOARCH, "v0.0.0"); err != nil {
		return []CheckResult{fail("platform", fmt.Sprintf("%s/%s has no official GitHub Actions runner", env.GOOS, env.GOARCH),
			"Baremetal runs the official runner, which exists for linux (amd64, arm64), macOS (amd64, arm64) and Windows (amd64, arm64).")}
	}

	return []CheckResult{ok("platform", fmt.Sprintf("%s/%s is supported by the official runner", env.GOOS, env.GOARCH))}
}

func checkDataDir(env DoctorEnv) []CheckResult {
	cfg := env.Cfg

	var out []CheckResult

	if err := env.WritableDir(cfg.DataDir); err != nil {
		out = append(out, fail("data directory", fmt.Sprintf("%s is not writable: %v", cfg.DataDir, err),
			"Create it and give the user that runs Baremetal write access (for a system service: chown to the service account)."))

		return out
	}

	out = append(out, ok("data directory", cfg.DataDir+" is writable"))

	free, err := env.DiskFree(cfg.DataDir)
	if err != nil {
		return append(out, warn("disk space", "could not determine free space: "+err.Error(), "Check that the data directory is on a mounted, readable volume."))
	}

	var need resources.Bytes

	for _, p := range cfg.Pools {
		need = max(need, p.Runner.Disk)
	}

	reserve := cfg.Node.EffectiveReserve(resources.Host{DiskFree: free}).Disk

	switch {
	case free < resources.GiB:
		out = append(out, fail("disk space", fmt.Sprintf("only %s free on the data volume", free), "Free up disk space: runners cannot start without room for their workspace."))
	case free < need+reserve:
		out = append(out, warn("disk space", fmt.Sprintf("%s free, but a runner may need %s plus a %s host reserve", free, need, reserve),
			"Free up space, lower pools[].runner.disk / node.reserve.disk, or move data_dir to a larger volume."))
	default:
		out = append(out, ok("disk space", fmt.Sprintf("%s free (largest runner reservation %s, host reserve %s)", free, need, reserve)))
	}

	return out
}

const patFix = "The token was rejected or lacks permission. Repository scope: classic PAT with `repo`, or fine-grained with Administration read/write. " +
	"Organization scope: classic `admin:org`, or fine-grained Organization 'Self-hosted runners' read/write. See docs/github-authentication.md."

// checkGitHub verifies credentials and permissions for every GitHub target.
// With several targets each result names the target it is about.
func checkGitHub(ctx context.Context, env DoctorEnv) []CheckResult {
	if !env.Cfg.MultiTarget() {
		return checkGitHubTarget(ctx, env)
	}

	var out []CheckResult

	for i, t := range env.Cfg.EffectiveTargets() {
		te := env
		te.Cfg = env.Cfg.ForTarget(t)

		if i > 0 {
			te.Reach = nil // connectivity to api.github.com is the same for every target
		}

		for _, r := range checkGitHubTarget(ctx, te) {
			if r.Name != "github connectivity" {
				r.Name += " (" + t.Name + ")"
			}

			out = append(out, r)
		}
	}

	return out
}

func checkGitHubTarget(ctx context.Context, env DoctorEnv) []CheckResult {
	cfg := env.Cfg

	var out []CheckResult

	// Credentials present?
	switch cfg.GitHub.Auth.Type {
	case "app":
		if _, err := secrets.Load("", cfg.GitHub.Auth.App.PrivateKeyFile); err != nil {
			return append(out, fail("github credentials", "GitHub App private key unavailable: "+err.Error(),
				"Check github.auth.app.private_key_file exists and is readable only by the service user (chmod 600)."))
		}
	default:
		if _, err := secrets.Load(cfg.GitHub.Auth.TokenEnv, cfg.GitHub.Auth.TokenFile); err != nil {
			fix := fmt.Sprintf("Run `baremetal init` again, or store a token with 0600 permissions in %s (or set %s).", cfg.GitHub.Auth.TokenFile, cfg.GitHub.Auth.TokenEnv)
			if errors.Is(err, secrets.ErrInsecure) {
				fix = "Restrict the file: chmod 600 " + cfg.GitHub.Auth.TokenFile

				return append(out, fail("github credentials", err.Error(), fix))
			}

			return append(out, fail("github credentials", "no GitHub token found", fix))
		}
	}

	if env.Reach != nil {
		if err := env.Reach(ctx); err != nil {
			out = append(out, warn("github connectivity", "cannot reach api.github.com:443: "+err.Error(),
				"Check DNS, firewall and proxy settings (HTTPS_PROXY is honored by the GitHub client)."))
		} else {
			out = append(out, ok("github connectivity", "api.github.com is reachable"))
		}
	}

	if env.GitHub == nil {
		return append(out, ok("github credentials", "present (API check skipped)"))
	}

	chk, err := env.GitHub(cfg)
	if err != nil {
		return append(out, fail("github credentials", err.Error(), patFix))
	}

	names := make([]string, 0, len(cfg.Pools))
	for _, p := range cfg.Pools {
		names = append(names, p.Name)
	}

	if err := chk.Check(ctx, names); err != nil {
		if errors.Is(err, github.ErrAuth) {
			return append(out, fail("github credentials", "GitHub rejected the credentials: "+err.Error(), patFix))
		}

		return append(out, warn("github credentials", "could not verify credentials: "+err.Error(), "Re-run when GitHub is reachable; transient errors are normal."))
	}

	return append(out, ok("github credentials", "valid; API permissions are sufficient for scale sets"))
}

func checkRunnerDist(env DoctorEnv) []CheckResult {
	cfg := env.Cfg

	entries, err := env.ReadDir(cfg.Runner.CacheDir)
	if err == nil {
		for _, e := range entries {
			if env.Exists(filepath.Join(cfg.Runner.CacheDir, e.Name(), env.GOOS+"-"+env.GOARCH, ".verified")) {
				return []CheckResult{ok("runner distribution", fmt.Sprintf("official runner %s is cached and checksum-verified", e.Name()))}
			}
		}
	}

	return []CheckResult{warn("runner distribution", "no verified runner in "+cfg.Runner.CacheDir,
		"It is downloaded on first use. To fetch it now run `baremetal init` again; behind a proxy make sure api.github.com and github.com are reachable.")}
}

func checkExecutors(ctx context.Context, env DoctorEnv) []CheckResult {
	if env.Executors == nil {
		return nil
	}

	avail := env.Executors(ctx, env.Cfg)

	var out []CheckResult

	seen := map[string]bool{}

	for _, p := range env.Cfg.Pools {
		if seen[p.Executor] {
			continue
		}

		seen[p.Executor] = true

		err := avail[p.Executor]

		if _, known := avail[p.Executor]; !known {
			out = append(out, fail("executor "+p.Executor, fmt.Sprintf("pool %q uses executor %q, which is not available in this build", p.Name, p.Executor),
				"Use `native`, or upgrade baremetal to a release that includes this executor."))

			continue
		}

		if err != nil {
			fix := "See docs/executors.md."
			if p.Executor == config.ExecContainer {
				fix = "Install and start Docker or Podman, and make sure the Baremetal user can use it (e.g. member of the docker group)."
			}

			out = append(out, fail("executor "+p.Executor, fmt.Sprintf("pool %q: %v", p.Name, err), fix))

			continue
		}

		out = append(out, ok("executor "+p.Executor, fmt.Sprintf("available for pool %q", p.Name)))
	}

	return out
}

func checkOSSpecific(ctx context.Context, env DoctorEnv) []CheckResult {
	switch env.GOOS {
	case "linux":
		return checkLinux(ctx, env)
	case "darwin":
		return checkDarwin(ctx, env)
	case "windows":
		return checkWindows(env)
	}

	return nil
}

func checkLinux(ctx context.Context, env DoctorEnv) []CheckResult {
	var out []CheckResult

	// The .NET based runner needs ICU unless invariant globalization is set.
	icu, err := env.Run(ctx, "ldconfig", "-p")
	switch {
	case err != nil:
		out = append(out, warn("runner dependencies", "could not inspect shared libraries (ldconfig): "+err.Error(),
			"The runner needs libicu, libssl and libkrb5; see https://docs.github.com/actions/hosting-your-own-runners."))
	case !strings.Contains(icu, "libicu"):
		out = append(out, fail("runner dependencies", "libicu was not found",
			"Install it (Debian/Ubuntu: `sudo apt-get install libicu-dev`; Fedora/RHEL: `sudo dnf install libicu`), or run the runner dependency script bin/installdependencies.sh from the runner distribution."))
	default:
		out = append(out, ok("runner dependencies", "libicu found"))
	}

	if _, err := env.LookPath("systemctl"); err != nil {
		out = append(out, warn("systemd", "systemctl not found", "Without systemd run `baremetal run` under your own supervisor (runit, supervisord, a container)."))
	} else {
		out = append(out, ok("systemd", "systemctl is available"))
	}

	return out
}

func checkDarwin(ctx context.Context, env DoctorEnv) []CheckResult {
	var out []CheckResult

	if p, err := env.Run(ctx, "xcode-select", "-p"); err != nil {
		out = append(out, warn("xcode command line tools", "not installed",
			"Install them with `xcode-select --install` (full Xcode from the App Store is needed for iOS/macOS app builds)."))
	} else {
		out = append(out, ok("xcode command line tools", strings.TrimSpace(p)))
	}

	if _, err := env.LookPath("caffeinate"); err != nil {
		out = append(out, warn("caffeinate", "not found", "It ships with macOS; without it `executors.native.caffeinate` cannot keep the Mac awake during jobs."))
	} else {
		out = append(out, ok("caffeinate", "available (enable with executors.native.caffeinate: true; Baremetal never changes system sleep settings)"))
	}

	// GUI session: Xcode/Simulator/keychain work needs the Aqua session.
	if name, err := env.Run(ctx, "launchctl", "managername"); err != nil {
		out = append(out, warn("gui session", "could not determine the launchd session type: "+err.Error(), ""))
	} else if strings.TrimSpace(name) != "Aqua" {
		out = append(out, warn("gui session", fmt.Sprintf("running in a %q session, not a logged-in graphical (Aqua) session", strings.TrimSpace(name)),
			"iOS Simulator, UI tests and login-keychain signing need a logged-in GUI session: log in on the Mac and install the service as a LaunchAgent (default), not a daemon."))
	} else {
		out = append(out, ok("gui session", "running in a graphical (Aqua) session"))
	}

	return out
}

func checkWindows(env DoctorEnv) []CheckResult {
	var out []CheckResult

	if env.Elevated {
		out = append(out, ok("administrator rights", "this shell is elevated (installing the service works)"))
	} else {
		out = append(out, warn("administrator rights", "this shell is not elevated",
			"Installing or controlling the Windows service needs an Administrator PowerShell. Running `baremetal run` in a normal shell works without it."))
	}

	out = append(out, ok("interactive desktop", "note: Windows services run in session 0 with no interactive desktop; jobs needing a GUI must run `baremetal run` inside a logged-in user session instead"))

	return out
}

func checkNetworkSafety(env DoctorEnv) []CheckResult {
	cfg := env.Cfg
	if cfg.Mode == config.ModeAgent {
		return nil
	}

	host, _, err := net.SplitHostPort(cfg.Controller.Listen)
	if err != nil {
		return nil
	}

	ip := net.ParseIP(host)
	if host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return []CheckResult{ok("controller exposure", "controller listens on loopback only ("+cfg.Controller.Listen+")")}
	}

	if cfg.Mode == config.ModeStandalone {
		return []CheckResult{warn("controller exposure", "controller.listen is "+cfg.Controller.Listen+" but standalone mode has no remote agents",
			"Set controller.listen back to 127.0.0.1:7443 unless you switch to controller mode.")}
	}

	return []CheckResult{warn("controller exposure", fmt.Sprintf("the agent endpoint listens on %s, reachable from the network", cfg.Controller.Listen),
		"Expose it only to a trusted network or VPN; agents authenticate with mutual TLS but the port should not be on the public internet.")}
}

func checkPKI(ctx context.Context, env DoctorEnv) []CheckResult {
	dir := filepath.Join(env.Cfg.DataDir, "pki")

	entries, err := env.ReadDir(dir)
	if err != nil {
		if env.Cfg.Mode == config.ModeAgent {
			return []CheckResult{fail("node certificate", "no certificate directory at "+dir, "Enroll this node: `baremetal join --controller <host:port> --token <token>`.")}
		}

		return nil // distributed mode not in use
	}

	var out []CheckResult

	found := false

	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || (!strings.HasSuffix(n, ".crt") && !strings.HasSuffix(n, ".pem")) {
			continue
		}

		data, err := env.ReadFile(filepath.Join(dir, n))
		if err != nil {
			out = append(out, fail("certificate "+n, err.Error(), "Check file permissions."))

			continue
		}

		for {
			var blk *pem.Block

			blk, data = pem.Decode(data)
			if blk == nil {
				break
			}

			if blk.Type != "CERTIFICATE" {
				continue
			}

			found = true

			c, err := x509.ParseCertificate(blk.Bytes)
			if err != nil {
				out = append(out, fail("certificate "+n, "unparseable certificate: "+err.Error(), "Re-enroll the node."))

				continue
			}

			now := env.Now()

			switch {
			case now.Before(c.NotBefore):
				out = append(out, fail("certificate "+n, "not valid before "+c.NotBefore.Format(time.RFC3339), "Check the system clock (NTP)."))
			case now.After(c.NotAfter):
				out = append(out, fail("certificate "+n, "expired on "+c.NotAfter.Format(time.RFC3339), "Re-enroll the node with a fresh token: `baremetal nodes invite` on the controller, then `baremetal join`."))
			case now.Add(30 * 24 * time.Hour).After(c.NotAfter):
				out = append(out, warn("certificate "+n, "expires on "+c.NotAfter.Format(time.RFC3339), "Renew or re-enroll before it expires."))
			default:
				out = append(out, ok("certificate "+n, "valid until "+c.NotAfter.Format(time.RFC3339)))
			}
		}
	}

	if !found && env.Cfg.Mode == config.ModeAgent {
		out = append(out, fail("node certificate", "no certificate found in "+dir, "Enroll this node: `baremetal join --controller <host:port> --token <token>`."))
	}

	if env.Cfg.Mode == config.ModeAgent && env.Cfg.Agent.Controller != "" && env.Dial != nil {
		if err := env.Dial(ctx, env.Cfg.Agent.Controller); err != nil {
			out = append(out, fail("controller reachability", fmt.Sprintf("cannot connect to %s: %v", env.Cfg.Agent.Controller, err),
				"Check the address, that the controller is running and that firewalls allow this node to connect outbound."))
		} else {
			out = append(out, ok("controller reachability", env.Cfg.Agent.Controller+" accepts connections"))
		}
	}

	return out
}

func checkService(ctx context.Context, env DoctorEnv) []CheckResult {
	if env.ServiceStatus == nil {
		return nil
	}

	st, err := env.ServiceStatus(ctx)
	if err != nil {
		return []CheckResult{warn("service", "could not query the OS service: "+err.Error(), "Run `baremetal service status` for details.")}
	}

	switch st.State {
	case service.StateRunning:
		return []CheckResult{ok("service", "installed and running")}
	case service.StateNotInstalled:
		return []CheckResult{warn("service", "not installed", "Install it with `baremetal service install` (or run `baremetal run` in a terminal).")}
	case service.StateFailed:
		return []CheckResult{fail("service", "installed but failed", "See `baremetal logs` and `baremetal service status`; restart with `baremetal service restart`.")}
	}

	return []CheckResult{warn("service", "installed but not running", "Start it with `baremetal service start`.")}
}
