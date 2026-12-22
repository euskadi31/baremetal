package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/euskadi31/baremetal/internal/cachetrim"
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
	if c.MultiTarget() {
		c.validateTargets(v)

		return
	}

	if _, err := ParseGitHubURL(c.GitHub.URL); err != nil {
		v.add("github.url", "%v", err)
	}

	validateAuth(v, "github.auth", c.GitHub.Auth)
}

// validateTargets checks the multi-target form: github.url must be empty (it
// would be ambiguous), names and URLs are unique, and each target's effective
// credentials are complete.
func (c *Config) validateTargets(v *validator) {
	if c.GitHub.URL != "" {
		v.add("github.url", "must be empty when targets is used: move %q into the targets list (github.auth and github.runner_group remain the defaults targets inherit)", c.GitHub.URL)
	}

	names, urls := map[string]int{}, map[string]int{}

	for i, t := range c.Targets {
		at := fmt.Sprintf("targets[%d]", i)

		target, err := ParseGitHubURL(t.URL)
		if err != nil {
			v.add(at+".url", "%v", err)
		} else if j, dup := urls[strings.ToLower(target.URL)]; dup {
			v.add(at+".url", "duplicate target %s (also targets[%d])", target.URL, j)
		} else {
			urls[strings.ToLower(target.URL)] = i
		}

		switch {
		case !poolNameRe.MatchString(t.Name):
			v.add(at+".name", "%q must match %s (lowercase letters, digits, '.', '_' or '-')", t.Name, poolNameRe)
		default:
			if j, dup := names[t.Name]; dup {
				v.add(at+".name", "duplicate target name %q (also targets[%d])", t.Name, j)
			}

			names[t.Name] = i
		}

		validateAuth(v, at+".auth", t.Auth)
	}

	for i, p := range c.Pools {
		for _, ref := range p.Targets {
			if _, ok := names[ref]; !ok {
				v.add(fmt.Sprintf("pools[%d].targets", i), "unknown target %q; known targets: %s", ref, strings.Join(sortedKeys(names), ", "))
			}
		}
	}

	for name := range names {
		if len(c.PoolsFor(name)) == 0 {
			v.add("targets", "target %q is served by no pool; add it to a pool's targets (or leave pools[].targets empty to serve every target)", name)
		}
	}
}

func validateAuth(v *validator, at string, a AuthConfig) {
	switch a.Type {
	case "pat":
		if a.TokenFile == "" && a.TokenEnv == "" {
			v.add(at, "pat auth needs token_file or token_env")
		}
	case "app":
		if a.App.ClientID == "" {
			v.add(at+".app.client_id", "required for app auth")
		}

		if a.App.InstallationID <= 0 {
			v.add(at+".app.installation_id", "required for app auth")
		}

		if a.App.PrivateKeyFile == "" {
			v.add(at+".app.private_key_file", "required for app auth")
		}
	default:
		v.add(at+".type", "must be pat or app (got %q)", a.Type)
	}
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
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

		if c.Node.WorkDir != "" && insideDir(p, c.Node.WorkDir) {
			v.add(fmt.Sprintf("cache.persistent_paths[%d]", i), "%q is inside node.work_dir, which is wiped after every job; choose a path outside %q", p, c.Node.WorkDir)
		}
	}

	c.validateCacheLimits(v)
}

// validateCacheLimits refuses limits that could delete more than a cache:
// trimming deletes files, so the path must be a dedicated cache directory.
func (c *Config) validateCacheLimits(v *validator) {
	seen := map[string]bool{}

	for i, l := range c.Cache.Limits {
		key := fmt.Sprintf("cache.limits[%d]", i)

		if l.MaxSize <= 0 {
			v.add(key+".max_size", "must be a positive size (e.g. 50GiB)")
		}

		if l.Path == "" || !filepath.IsAbs(l.Path) {
			v.add(key+".path", "must be an absolute path (got %q)", l.Path)

			continue
		}

		p := filepath.Clean(l.Path)
		if filepath.Dir(p) == p {
			v.add(key+".path", "%q is the root of a file system; name the cache directory itself", l.Path)

			continue
		}

		if seen[p] {
			v.add(key+".path", "%q is listed twice", l.Path)
		}

		seen[p] = true

		for _, own := range [][2]string{{"data_dir", c.DataDir}, {"node.work_dir", c.Node.WorkDir}, {"runner.cache_dir", c.Runner.CacheDir}} {
			switch name, dir := own[0], own[1]; {
			case dir == "":
			case insideDir(p, dir):
				v.add(key+".path", "%q is inside %s, which Baremetal manages itself", l.Path, name)
			case insideDir(dir, p):
				v.add(key+".path", "%q contains %s (%s): trimming it would delete Baremetal's own files", l.Path, name, dir)
			}
		}

		if home, err := os.UserHomeDir(); err == nil && insideDir(home, p) {
			v.add(key+".path", "%q contains the home directory %s; name the cache directory itself", l.Path, home)
		}

		if kind := cachetrim.BuildTree(p); kind != "" {
			v.add(key+".path", "%q is %s, not a cache: deleting some of its files breaks builds. "+
				"Limit a cache whose files are independent instead, such as Bazel's --disk_cache or --repository_cache", l.Path, kind)
		}
	}
}

// insideDir reports whether p is dir or below it, comparing cleaned paths
// with either separator (and, on Windows, ignoring case).
func insideDir(p, dir string) bool {
	norm := func(s string) string {
		s = filepath.Clean(filepath.FromSlash(strings.ReplaceAll(s, "\\", "/")))
		if runtime.GOOS == "windows" {
			s = strings.ToLower(s)
		}

		return s
	}

	p, dir = norm(p), norm(dir)
	if p == dir {
		return true
	}

	rel, err := filepath.Rel(dir, p)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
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

		if len(p.Targets) > 0 && !c.MultiTarget() {
			v.add(at+".targets", "only valid with the top-level targets list; with a single github.url every pool serves that target")
		}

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

	if p.MaxRunners < 0 {
		v.add(at+".max_runners", "must not be negative (got %d); omit it to let the nodes decide", p.MaxRunners)
	}

	if p.MinIdle < 0 {
		v.add(at+".min_idle", "must not be negative")
	}

	if p.MaxRunners > 0 && p.MinIdle > p.MaxRunners {
		v.add(at+".min_idle", "min_idle (%d) must not exceed max_runners (%d)", p.MinIdle, p.MaxRunners)
	}

	for _, l := range p.Labels {
		if strings.TrimSpace(l) == "" {
			v.add(at+".labels", "labels must not be blank")
		}
	}
}
