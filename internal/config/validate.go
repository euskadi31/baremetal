package config

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/euskadi31/baremetal/internal/resources"
)

// Issue is one validation problem with an actionable hint.
type Issue struct {
	Path    string
	Message string
}

func (i Issue) String() string { return i.Path + ": " + i.Message }

// ValidationError aggregates every problem found so the user can fix them
// in one pass.
type ValidationError struct{ Issues []Issue }

func (e *ValidationError) Error() string {
	lines := make([]string, 0, len(e.Issues))
	for _, i := range e.Issues {
		lines = append(lines, "  - "+i.String())
	}

	return fmt.Sprintf("invalid configuration (%d problem(s)):\n%s", len(e.Issues), strings.Join(lines, "\n"))
}

var poolNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

var (
	knownOS       = []string{"linux", "darwin", "windows"}
	knownArch     = []string{"amd64", "arm64"}
	reservedExecs = []string{"sandbox", "microvm", "vm"}
)

// Validate checks the configuration for the given mode. It never mutates c.
func (c *Config) Validate() error {
	var v validator

	c.validateGeneral(&v)

	if c.Mode != ModeAgent {
		c.validateGitHub(&v)
		c.validatePools(&v)
		c.validateExecutors(&v)
	}

	if c.Mode == ModeAgent && c.Agent.Controller == "" {
		v.add("agent.controller", "required in agent mode; run `baremetal join --controller <host:port> --token <token>`")
	}

	if len(v.issues) > 0 {
		return &ValidationError{Issues: v.issues}
	}

	return nil
}

type validator struct{ issues []Issue }

func (v *validator) add(path, format string, args ...any) {
	v.issues = append(v.issues, Issue{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (c *Config) validateGeneral(v *validator) {
	if c.Version != CurrentVersion {
		v.add("version", "unsupported version %d (this binary supports %d)", c.Version, CurrentVersion)
	}

	if !slices.Contains([]string{ModeStandalone, ModeController, ModeAgent}, c.Mode) {
		v.add("mode", "must be one of standalone, controller, agent (got %q)", c.Mode)
	}

	if !slices.Contains([]string{"debug", "info", "warn", "error"}, c.Log.Level) {
		v.add("log.level", "must be debug, info, warn or error (got %q)", c.Log.Level)
	}

	if !slices.Contains([]string{"text", "json"}, c.Log.Format) {
		v.add("log.format", "must be text or json (got %q)", c.Log.Format)
	}

	if c.DataDir == "" {
		v.add("data_dir", "must not be empty")
	}

	if c.Node.CPUOvercommit != 0 && c.Node.CPUOvercommit < 1 {
		v.add("node.cpu_overcommit", "must be >= 1 (or 0 to disable); got %v", c.Node.CPUOvercommit)
	}

	if c.Node.MaxRunners < 0 {
		v.add("node.max_runners", "must not be negative")
	}

	if c.Node.Reserve.CPU < 0 || c.Node.Reserve.Memory < 0 || c.Node.Reserve.Disk < 0 {
		v.add("node.reserve", "values must not be negative")
	}

	if c.Controller.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Controller.Listen); err != nil {
			v.add("controller.listen", "must be host:port: %v", err)
		}
	}

	if c.Observability.MetricsListen != "" {
		if _, _, err := net.SplitHostPort(c.Observability.MetricsListen); err != nil {
			v.add("observability.metrics_listen", "must be host:port: %v", err)
		}
	}

	if !slices.Contains([]string{"auto", "docker", "podman"}, c.Executors.Container.Runtime) {
		v.add("executors.container.runtime", "must be auto, docker or podman (got %q)", c.Executors.Container.Runtime)
	}

	if c.Runner.StopGrace < 0 || c.Runner.RegistrationTimeout < 0 || c.Runner.IdleGrace < 0 {
		v.add("runner", "durations must not be negative")
	}
}

func (c *Config) validateGitHub(v *validator) {
	if _, err := ParseGitHubURL(c.GitHub.URL); err != nil {
		v.add("github.url", "%v", err)
	}

	switch c.GitHub.Auth.Type {
	case "pat":
		if c.GitHub.Auth.TokenFile == "" && c.GitHub.Auth.TokenEnv == "" {
			v.add("github.auth", "pat auth needs token_file or token_env")
		}
	case "app":
		app := c.GitHub.Auth.App
		if app.ClientID == "" {
			v.add("github.auth.app.client_id", "required for app auth")
		}

		if app.InstallationID <= 0 {
			v.add("github.auth.app.installation_id", "required for app auth")
		}

		if app.PrivateKeyFile == "" {
			v.add("github.auth.app.private_key_file", "required for app auth")
		}
	default:
		v.add("github.auth.type", "must be pat or app (got %q)", c.GitHub.Auth.Type)
	}
}

var (
	imageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)
	accountRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)
)

func (c *Config) validateExecutors(v *validator) {
	usesUser, usesContainer := false, false

	for i := range c.Pools {
		usesUser = usesUser || c.Pools[i].Executor == ExecUser
		usesContainer = usesContainer || c.Pools[i].Executor == ExecContainer

		if img := c.Pools[i].Image; img != "" && !imageRefRe.MatchString(img) {
			v.add(fmt.Sprintf("pools[%d].image", i), "%q is not a valid image reference (no spaces, must not start with '-')", img)
		}
	}

	if usesUser {
		switch acct := c.Executors.User.Account; {
		case acct == "":
			v.add("executors.user.account", "required when a pool uses the user executor")
		case acct == "root" || acct == "0" || acct == "Administrator":
			v.add("executors.user.account", "%q is a privileged account: jobs must never run as root or administrator; use a dedicated unprivileged account", acct)
		case !accountRe.MatchString(acct):
			v.add("executors.user.account", "%q is not a valid account name", acct)
		}
	}

	if usesContainer || c.Executors.Container.Privileged || c.Executors.Container.MountDockerSocket {
		ct := c.Executors.Container
		if !slices.Contains([]string{"missing", "always", "never"}, ct.PullPolicy) {
			v.add("executors.container.pull_policy", "must be missing, always or never (got %q)", ct.PullPolicy)
		}

		if ct.PidsLimit < 0 {
			v.add("executors.container.pids_limit", "must not be negative")
		}

		if ct.Image != "" && !imageRefRe.MatchString(ct.Image) {
			v.add("executors.container.image", "%q is not a valid image reference", ct.Image)
		}
	}

	for i, p := range c.Cache.PersistentPaths {
		if p == "" {
			v.add(fmt.Sprintf("cache.persistent_paths[%d]", i), "must not be empty")

			continue
		}

		if c.Node.WorkDir != "" && (p == c.Node.WorkDir || strings.HasPrefix(p, strings.TrimRight(c.Node.WorkDir, "/\\")+"/") || strings.HasPrefix(p, strings.TrimRight(c.Node.WorkDir, "/\\")+"\\")) {
			v.add(fmt.Sprintf("cache.persistent_paths[%d]", i), "%q is inside node.work_dir, which is wiped after every job; choose a path outside %q", p, c.Node.WorkDir)
		}
	}
}

func (c *Config) validatePools(v *validator) {
	if len(c.Pools) == 0 {
		v.add("pools", "at least one pool is required; run `baremetal init` to generate one")

		return
	}

	seen := map[string]int{}

	for i := range c.Pools {
		p := &c.Pools[i]
		at := fmt.Sprintf("pools[%d]", i)

		if !poolNameRe.MatchString(p.Name) {
			v.add(at+".name", "%q must match %s", p.Name, poolNameRe)
		} else if j, dup := seen[p.Name]; dup {
			v.add(at+".name", "duplicate pool name %q (also pools[%d])", p.Name, j)
		}

		seen[p.Name] = i

		validatePool(v, at, p, c.Executors)
	}
}

func validatePool(v *validator, at string, p *Pool, ex ExecutorsConfig) {
	if !slices.Contains(knownOS, p.OS) {
		v.add(at+".os", "must be one of %v (got %q)", knownOS, p.OS)
	}

	if !slices.Contains(knownArch, p.Arch) {
		v.add(at+".arch", "must be one of %v (got %q)", knownArch, p.Arch)
	}

	switch {
	case slices.Contains(reservedExecs, p.Executor):
		v.add(at+".executor", "%q is reserved for a future release and is not implemented; use native, user or container", p.Executor)
	case !slices.Contains([]string{ExecNative, ExecUser, ExecContainer}, p.Executor):
		v.add(at+".executor", "unknown executor %q; must be native, user or container", p.Executor)
	case p.Executor == ExecContainer && p.OS != "linux":
		v.add(at+".executor", "the container executor is only supported on linux pools (pool os is %q)", p.OS)
	case p.Executor == ExecContainer && p.Image == "" && ex.Container.Image == "":
		v.add(at+".image", "container pools need an image (set pool image or executors.container.image)")
	case p.Executor == ExecUser && p.OS == "windows":
		v.add(at+".executor", "the user executor is not available on windows in this version; use native")
	}

	if p.Runner.CPU <= 0 || p.Runner.Memory <= 0 || p.Runner.Disk <= 0 {
		v.add(at+".runner", "cpu, memory and disk reservations must all be positive (got cpu=%s memory=%s disk=%s)",
			p.Runner.CPU, p.Runner.Memory, p.Runner.Disk)
	}

	if p.Runner.Memory > 0 && p.Runner.Memory < 256*resources.MiB {
		v.add(at+".runner.memory", "%s is too small for a GitHub runner (minimum 256MiB)", p.Runner.Memory)
	}

	if p.MaxRunners < 1 {
		v.add(at+".max_runners", "must be at least 1 (got %d)", p.MaxRunners)
	}

	if p.MinIdle < 0 {
		v.add(at+".min_idle", "must not be negative")
	}

	if p.MinIdle > p.MaxRunners {
		v.add(at+".min_idle", "min_idle (%d) must not exceed max_runners (%d)", p.MinIdle, p.MaxRunners)
	}

	for _, l := range p.Labels {
		if strings.TrimSpace(l) == "" {
			v.add(at+".labels", "labels must not be blank")
		}
	}
}
