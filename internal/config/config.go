// Package config loads, defaults and validates the Baremetal YAML
// configuration. The schema is versioned; see docs/configuration.md for the
// migration strategy.
package config

import (
	"github.com/euskadi31/baremetal/internal/resources"
)

// CurrentVersion is the configuration schema version this binary writes and
// understands natively.
const CurrentVersion = 1

// Operating modes.
const (
	ModeStandalone = "standalone"
	ModeController = "controller"
	ModeAgent      = "agent"
)

// Executor names.
const (
	ExecNative    = "native"
	ExecUser      = "user"
	ExecContainer = "container"
)

// Config is the root of the YAML document.
type Config struct {
	Version       int                 `yaml:"version"`
	Mode          string              `yaml:"mode"`
	DataDir       string              `yaml:"data_dir"`
	Log           LogConfig           `yaml:"log"`
	GitHub        GitHubConfig        `yaml:"github"`
	Targets       []TargetConfig      `yaml:"targets,omitempty"`
	Controller    ControllerConfig    `yaml:"controller"`
	Agent         AgentConfig         `yaml:"agent"`
	Node          NodeConfig          `yaml:"node"`
	Pools         []Pool              `yaml:"pools"`
	Runner        RunnerConfig        `yaml:"runner"`
	Executors     ExecutorsConfig     `yaml:"executors"`
	Security      SecurityConfig      `yaml:"security"`
	Cache         CacheConfig         `yaml:"cache"`
	Observability ObservabilityConfig `yaml:"observability"`
}

// LogConfig controls structured logging.
type LogConfig struct {
	Level  string `yaml:"level"`  // debug, info, warn, error
	Format string `yaml:"format"` // text, json
}

// GitHubConfig identifies the GitHub target and credentials. Only the
// controller (and standalone mode) ever reads these.
//
// With a single target, URL names it. With several (see Config.Targets), URL
// stays empty and RunnerGroup/Auth are the defaults every target inherits.
type GitHubConfig struct {
	// URL is https://github.com/<owner>/<repo> (repository scope) or
	// https://github.com/<org> (organization scope).
	URL         string     `yaml:"url"`
	RunnerGroup string     `yaml:"runner_group"`
	Auth        AuthConfig `yaml:"auth"`
}

// TargetConfig is one GitHub registration target (an organization or a
// repository) served by the same controller and fleet. Every pool registers one
// scale set per target it serves, and all of them share the nodes' resources.
type TargetConfig struct {
	// Name identifies the target in pool references, status and pool IDs
	// ("<name>/<pool>"). Default: derived from the URL (owner, or owner-repo).
	Name string `yaml:"name"`
	// URL is https://github.com/<org> or https://github.com/<owner>/<repo>.
	URL string `yaml:"url"`
	// RunnerGroup defaults to github.runner_group.
	RunnerGroup string `yaml:"runner_group"`
	// Auth defaults to github.auth when left empty (e.g. one classic token that
	// administers every organization). Fine-grained tokens and GitHub App
	// installations are per organization, so they usually need their own.
	Auth AuthConfig `yaml:"auth"`
}

// AuthConfig selects how the controller authenticates. Secret values never
// live in this file: they are referenced by file path or environment name.
type AuthConfig struct {
	Type      string        `yaml:"type"` // pat | app
	TokenFile string        `yaml:"token_file"`
	TokenEnv  string        `yaml:"token_env"`
	App       GitHubAppAuth `yaml:"app"`
}

// GitHubAppAuth references GitHub App credentials.
type GitHubAppAuth struct {
	ClientID       string `yaml:"client_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
}

// ControllerConfig configures the controller's agent-facing listener.
type ControllerConfig struct {
	// Listen is the gRPC address for remote agents. Loopback by default.
	Listen string `yaml:"listen"`
	// Advertise is the address agents should dial, when different from Listen.
	Advertise string `yaml:"advertise"`
	// LocalAgent also runs an agent on the controller's machine, so it runs
	// jobs too (what `baremetal controller --local-agent` does). It lets the
	// OS service, which runs `baremetal run`, start a combined node.
	LocalAgent bool `yaml:"local_agent"`
}

// AgentConfig configures a remote agent.
type AgentConfig struct {
	Controller string `yaml:"controller"` // host:port of the controller
}

// NodeConfig describes this machine's contribution to the fleet.
type NodeConfig struct {
	Name   string            `yaml:"name"`
	Labels map[string]string `yaml:"labels"`
	// Reserve is withheld from runners. Zero fields mean "automatic".
	Reserve resources.Reserve `yaml:"reserve"`
	// MaxRunners is how many runners (jobs) this node accepts at once. Zero
	// means as many as its free resources allow, after Reserve. Each node
	// decides its own concurrency: there is no fleet or pool ceiling.
	MaxRunners int `yaml:"max_runners"`
	// CPUOvercommit > 1 explicitly allows logical CPU overcommit. Memory and
	// disk are never overcommitted.
	CPUOvercommit float64 `yaml:"cpu_overcommit"`
	// WorkDir holds runner instance directories. Default: <data_dir>/work.
	WorkDir string `yaml:"work_dir"`
}

// Pool maps one GitHub runner scale set to a homogeneous kind of runner.
type Pool struct {
	Name     string   `yaml:"name"` // also the scale set name and default label
	Labels   []string `yaml:"labels"`
	OS       string   `yaml:"os"`
	Arch     string   `yaml:"arch"`
	Executor string   `yaml:"executor"`
	// Runner is the hard reservation per runner instance.
	Runner  resources.Spec `yaml:"runner"`
	MinIdle int            `yaml:"min_idle"`
	// LegacyMaxRunners is the former pools[].max_runners. Deprecated and
	// ignored: each node decides how many runners it accepts (node.max_runners
	// and its resources). It is still read so that existing files load, and
	// Deprecations reports it.
	LegacyMaxRunners int `yaml:"max_runners,omitempty"`
	// Nodes restricts placement to the named nodes. Empty means any match.
	Nodes []string `yaml:"nodes"`
	// NodeSelector requires matching node labels.
	NodeSelector map[string]string `yaml:"node_selector"`
	// Targets restricts the pool to the named entries of the top-level targets
	// list. Empty means every target. Only valid when targets is used.
	Targets []string `yaml:"targets,omitempty"`
	// Image is the OCI image for the container executor.
	Image string `yaml:"image"`
}

// RunnerConfig controls acquisition of the official GitHub runner.
type RunnerConfig struct {
	// Version is a release tag such as "v2.338.2" or "latest".
	Version string `yaml:"version"`
	// CacheDir stores verified distributions. Default: <data_dir>/cache/runner.
	CacheDir string `yaml:"cache_dir"`
	// RegistrationTimeout bounds how long a started runner may take to become ready.
	RegistrationTimeout Duration `yaml:"registration_timeout"`
	// StopGrace is the graceful-shutdown window before a forced kill.
	StopGrace Duration `yaml:"stop_grace"`
	// IdleGrace is how long a ready runner must be idle before scale-down may remove it.
	IdleGrace Duration `yaml:"idle_grace"`
}

// ExecutorsConfig holds executor-specific settings.
type ExecutorsConfig struct {
	Native    NativeConfig    `yaml:"native"`
	User      UserConfig      `yaml:"user"`
	Container ContainerConfig `yaml:"container"`
}

// UserConfig configures the dedicated-user executor. Baremetal does not create
// accounts: the named account must already exist, and the agent must be able to
// switch to it (see docs/executors.md).
type UserConfig struct {
	// Account is the existing unprivileged operating system user that runs jobs.
	Account string `yaml:"account"`
}

// NativeConfig configures the native process executor.
type NativeConfig struct {
	// Home overrides the HOME of runner processes. Empty = per-instance home.
	Home string `yaml:"home"`
	// EnvPassthrough lists host environment variable names visible to jobs
	// in addition to a minimal safe set.
	EnvPassthrough []string `yaml:"env_passthrough"`
	// ExtraPath entries are prepended to PATH for runners (services start with
	// a minimal PATH, e.g. /opt/homebrew/bin on macOS).
	ExtraPath []string `yaml:"extra_path"`
	// Caffeinate keeps macOS awake while jobs run (never changes system settings).
	Caffeinate bool `yaml:"caffeinate"`
}

// ContainerConfig configures the OCI executor.
type ContainerConfig struct {
	Runtime string `yaml:"runtime"` // auto | docker | podman
	// Image is the default OCI image for container pools
	// (default ghcr.io/actions/actions-runner:latest). It must match the node's
	// CPU architecture.
	Image string `yaml:"image"`
	// PullPolicy is missing (default), always or never.
	PullPolicy string `yaml:"pull_policy"`
	// PidsLimit caps processes per runner container (0 = default 4096).
	PidsLimit int `yaml:"pids_limit"`
	// Privileged, MountDockerSocket default to false and are never enabled
	// implicitly. They exist for workflows that need nested Docker.
	Privileged        bool `yaml:"privileged"`
	MountDockerSocket bool `yaml:"mount_docker_socket"`
}

// SecurityConfig holds explicit security acknowledgements.
type SecurityConfig struct {
	// AllowNativeOnPublicRepo must be true to attach a non-isolated executor
	// to a public repository.
	AllowNativeOnPublicRepo bool `yaml:"allow_native_on_public_repo"`
}

// CacheConfig lists persistent directories that cleanup must never delete.
type CacheConfig struct {
	PersistentPaths []string `yaml:"persistent_paths"`
	// Limits keep shared caches on this machine (build caches reused from one
	// job to the next) under a size, by deleting their least recently used files.
	Limits []CacheLimit `yaml:"limits"`
}

// CacheLimit bounds one cache directory.
type CacheLimit struct {
	Path    string          `yaml:"path"`
	MaxSize resources.Bytes `yaml:"max_size"`
}

// ObservabilityConfig configures optional telemetry.
type ObservabilityConfig struct {
	// MetricsListen, when set, serves Prometheus metrics (e.g. 127.0.0.1:9477).
	MetricsListen string `yaml:"metrics_listen"`
}
