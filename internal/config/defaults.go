package config

import (
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
)

// DefaultRunnerImage is the official GitHub runner image used by container pools.
const DefaultRunnerImage = "ghcr.io/actions/actions-runner:latest"

// Default listen address: loopback only. Remote agents require an explicit
// non-loopback address.
const DefaultControllerListen = "127.0.0.1:7443"

// DefaultDataDir returns the per-user data directory.
func DefaultDataDir() string {
	if v := os.Getenv("BAREMETAL_DATA_DIR"); v != "" {
		return v
	}

	switch runtime.GOOS {
	case "windows":
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			return filepath.Join(v, "Baremetal")
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Application Support", "Baremetal")
		}
	default:
		if v := os.Getenv("XDG_DATA_HOME"); v != "" {
			return filepath.Join(v, "baremetal")
		}

		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", "baremetal")
		}
	}

	return "baremetal-data"
}

// DefaultConfigPath returns the default config file location.
func DefaultConfigPath() string {
	if v := os.Getenv("BAREMETAL_CONFIG"); v != "" {
		return v
	}

	return filepath.Join(DefaultDataDir(), "config.yaml")
}

// ApplyDefaults fills zero fields with documented defaults. It never
// overrides a value the user set.
func (c *Config) ApplyDefaults() {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}

	if c.Mode == "" {
		c.Mode = ModeStandalone
	}

	if c.DataDir == "" {
		c.DataDir = DefaultDataDir()
	}

	if c.Log.Level == "" {
		c.Log.Level = "info"
	}

	if c.Log.Format == "" {
		c.Log.Format = "text"
	}

	if c.GitHub.RunnerGroup == "" {
		c.GitHub.RunnerGroup = "default"
	}

	if c.GitHub.Auth.Type == "" {
		c.GitHub.Auth.Type = "pat"
	}

	if c.GitHub.Auth.TokenEnv == "" {
		c.GitHub.Auth.TokenEnv = "BAREMETAL_GITHUB_TOKEN"
	}

	if c.GitHub.Auth.TokenFile == "" {
		c.GitHub.Auth.TokenFile = filepath.Join(c.DataDir, "secrets", "github-token")
	}

	for i := range c.Targets {
		c.Targets[i].applyDefaults(c)
	}

	if c.Controller.Listen == "" {
		c.Controller.Listen = DefaultControllerListen
	}

	if c.Node.Name == "" {
		if h, err := os.Hostname(); err == nil {
			c.Node.Name = h
		}
	}

	if c.Node.WorkDir == "" {
		c.Node.WorkDir = filepath.Join(c.DataDir, "work")
	}

	if c.Runner.Version == "" {
		c.Runner.Version = "latest"
	}

	if c.Runner.CacheDir == "" {
		c.Runner.CacheDir = filepath.Join(c.DataDir, "cache", "runner")
	}

	if c.Runner.RegistrationTimeout == 0 {
		c.Runner.RegistrationTimeout = Duration(2 * time.Minute)
	}

	if c.Runner.StopGrace == 0 {
		c.Runner.StopGrace = Duration(30 * time.Second)
	}

	if c.Runner.IdleGrace == 0 {
		c.Runner.IdleGrace = Duration(time.Minute)
	}

	if c.Executors.Container.Runtime == "" {
		c.Executors.Container.Runtime = "auto"
	}

	if c.Executors.Container.PullPolicy == "" {
		c.Executors.Container.PullPolicy = "missing"
	}

	if c.Executors.Container.Image == "" {
		c.Executors.Container.Image = DefaultRunnerImage
	}

	for i := range c.Pools {
		p := &c.Pools[i]
		if p.OS == "" {
			p.OS = runtime.GOOS
		}

		if p.Arch == "" {
			p.Arch = runtime.GOARCH
		}

		if p.Executor == "" {
			p.Executor = ExecNative
		}

		if len(p.Labels) == 0 && p.Name != "" {
			p.Labels = []string{p.Name}
		}

		if p.Executor == ExecContainer && p.Image == "" {
			p.Image = c.Executors.Container.Image
		}
	}
}

// applyDefaults fills a target from the github block: a missing name is
// derived from the URL, and an empty auth block inherits github.auth. A target
// with its own token-based auth but no token location gets a private token
// file of its own, never the shared one.
func (t *TargetConfig) applyDefaults(c *Config) {
	if t.Name == "" {
		t.Name = DeriveTargetName(t.URL)
	}

	if t.RunnerGroup == "" {
		t.RunnerGroup = c.GitHub.RunnerGroup
	}

	if t.Auth == (AuthConfig{}) {
		t.Auth = c.GitHub.Auth

		return
	}

	if t.Auth.Type == "" {
		t.Auth.Type = "pat"
	}

	if t.Auth.Type == "pat" && t.Auth.TokenFile == "" && t.Auth.TokenEnv == "" && t.Name != "" {
		t.Auth.TokenFile = TargetTokenFile(c.DataDir, t.Name)
	}
}

// TargetTokenFile is the default private token file of a named target.
func TargetTokenFile(dataDir, target string) string {
	return filepath.Join(dataDir, "secrets", "github-token-"+target)
}

// EffectiveReserve resolves zero ("automatic") reserve fields against the
// detected host. Defaults are conservative: leave one core (or a quarter of
// small hosts), 2 GiB of memory (1 GiB below 8 GiB) and 20 GiB of disk, but
// never more than a fifth of the free disk (at least 1 GiB): a fixed 20 GiB
// would leave a small disk offering nothing to runners.
func (n NodeConfig) EffectiveReserve(h resources.Host) resources.Reserve {
	r := n.Reserve

	if r.CPU == 0 {
		r.CPU = resources.Cores(1)
		if h.CPUs <= 2 {
			r.CPU = resources.Cores(h.CPUs) / 4
		}
	}

	if r.Memory == 0 {
		r.Memory = 2 * resources.GiB
		if h.Memory < 8*resources.GiB {
			r.Memory = resources.GiB
		}
	}

	if r.Disk == 0 {
		r.Disk = 20 * resources.GiB
		if h.DiskFree > 0 {
			r.Disk = min(r.Disk, max(h.DiskFree/5, resources.GiB))
		}
	}

	return r
}

// DefaultPoolFor proposes a conservative pool for host h and the given name.
// macOS gets a single heavy runner owning most of the machine (Xcode builds
// are memory and CPU hungry); other platforms get small slices.
func DefaultPoolFor(h resources.Host, name, executor string) Pool {
	p := Pool{Name: name, OS: h.OS, Arch: h.Arch, Executor: executor, Labels: []string{name}}

	off := h.Offerable(resources.Reserve{
		CPU: resources.Cores(1), Memory: 2 * resources.GiB, Disk: 20 * resources.GiB,
	})

	if h.OS == "darwin" {
		p.Runner = resources.Spec{
			CPU:    max(off.CPU, resources.Cores(1)),
			Memory: min(off.Memory, 12*resources.GiB),
			Disk:   min(off.Disk, 60*resources.GiB),
		}
		p.MaxRunners = 1

		return p
	}

	p.Runner = resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 20 * resources.GiB}
	fits := min(
		int(off.CPU/p.Runner.CPU),
		int(off.Memory/p.Runner.Memory),
		int(off.Disk/p.Runner.Disk),
	)
	p.MaxRunners = min(max(fits, 1), 4)

	return p
}
