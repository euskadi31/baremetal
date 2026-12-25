package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
)

const validYAML = `
version: 1
mode: standalone
data_dir: /tmp/bm
github:
  url: https://github.com/euskadi31/baremetal
pools:
  - name: baremetal-linux
    os: linux
    arch: amd64
    executor: native
    runner: {cpu: "2", memory: 4GiB, disk: 20GiB}
`

func mustParse(t *testing.T, s string) *Config {
	t.Helper()

	c, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func TestParseValidAndDefaults(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}

	checks := map[string]bool{
		"runner group default":   c.GitHub.RunnerGroup == "default",
		"auth pat":               c.GitHub.Auth.Type == "pat",
		"token env":              c.GitHub.Auth.TokenEnv == "BAREMETAL_GITHUB_TOKEN",
		"token file under data":  strings.HasPrefix(c.GitHub.Auth.TokenFile, filepath.FromSlash("/tmp/bm")),
		"loopback listen":        strings.HasPrefix(c.Controller.Listen, "127.0.0.1:"),
		"work dir":               c.Node.WorkDir == filepath.Join(filepath.FromSlash("/tmp/bm"), "work"),
		"labels default to name": len(c.Pools[0].Labels) == 1 && c.Pools[0].Labels[0] == "baremetal-linux",
		"runner version latest":  c.Runner.Version == "latest",
		"stop grace":             c.Runner.StopGrace.Std() == 30*time.Second,
		"memory parsed":          c.Pools[0].Runner.Memory == 4*resources.GiB,
		"cpu parsed":             c.Pools[0].Runner.CPU == resources.Cores(2),
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("default check failed: %s", name)
		}
	}
}

func TestParseErrors(t *testing.T) {
	t.Parallel()

	tests := []struct{ name, yaml, want string }{
		{"unknown key", "version: 1\nbogus: 1\n", "bogus"},
		{"future version", "version: 99\n", "newer than this binary"},
		{"bad yaml", "version: [", "parse config"},
		{"bad size", "pools:\n  - name: x\n    runner: {memory: lots}\n", "invalid resource quantity"},
		{"bad duration", "runner:\n  stop_grace: soon\n", "invalid duration"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want %q in error, got %v", tt.want, err)
			}
		})
	}
}

func TestParseEmptyDocument(t *testing.T) {
	t.Parallel()

	c, err := Parse(nil)
	if err != nil || c.Version != CurrentVersion || c.Mode != ModeStandalone {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	mutate := func(f func(c *Config)) *Config {
		c := mustParse(t, validYAML)
		f(c)

		return c
	}

	tests := []struct {
		name string
		cfg  *Config
		want string // substring expected in the error; "" = valid
	}{
		{"valid", mutate(func(*Config) {}), ""},
		{"bad mode", mutate(func(c *Config) { c.Mode = "cluster" }), "mode"},
		{"bad log level", mutate(func(c *Config) { c.Log.Level = "loud" }), "log.level"},
		{"bad log format", mutate(func(c *Config) { c.Log.Format = "xml" }), "log.format"},
		{"bad version", mutate(func(c *Config) { c.Version = 2 }), "version"},
		{"no github url", mutate(func(c *Config) { c.GitHub.URL = "" }), "github.url"},
		{"ghes unsupported", mutate(func(c *Config) { c.GitHub.URL = "https://ghe.example.com/o/r" }), "only github.com"},
		{"bad auth type", mutate(func(c *Config) { c.GitHub.Auth.Type = "oauth" }), "github.auth.type"},
		{"app missing fields", mutate(func(c *Config) { c.GitHub.Auth.Type = "app" }), "client_id"},
		{"pat without source", mutate(func(c *Config) { c.GitHub.Auth.TokenFile, c.GitHub.Auth.TokenEnv = "", "" }), "token_file or token_env"},
		{"no pools", mutate(func(c *Config) { c.Pools = nil }), "at least one pool"},
		{"dup pools", mutate(func(c *Config) { c.Pools = append(c.Pools, c.Pools[0]) }), "duplicate pool name"},
		{"bad pool name", mutate(func(c *Config) { c.Pools[0].Name = "Bad Name" }), "must match"},
		{"unknown executor", mutate(func(c *Config) { c.Pools[0].Executor = "wasm" }), "unknown executor"},
		{"reserved microvm", mutate(func(c *Config) { c.Pools[0].Executor = "microvm" }), "reserved for a future release"},
		{"reserved vm", mutate(func(c *Config) { c.Pools[0].Executor = "vm" }), "not implemented"},
		{"container on mac", mutate(func(c *Config) { c.Pools[0].Executor, c.Pools[0].OS = ExecContainer, "darwin" }), "only supported on linux"},
		{"container no image", mutate(func(c *Config) {
			c.Pools[0].Executor, c.Pools[0].Image, c.Executors.Container.Image = ExecContainer, "", ""
		}), "need an image"},
		{"user on windows", mutate(func(c *Config) { c.Pools[0].Executor, c.Pools[0].OS = ExecUser, "windows" }), "not available on windows"},
		{"bad os", mutate(func(c *Config) { c.Pools[0].OS = "plan9" }), "pools[0].os"},
		{"bad arch", mutate(func(c *Config) { c.Pools[0].Arch = "riscv" }), "pools[0].arch"},
		{"zero resources", mutate(func(c *Config) { c.Pools[0].Runner = resources.Spec{} }), "must all be positive"},
		{"tiny memory", mutate(func(c *Config) { c.Pools[0].Runner.Memory = 64 * resources.MiB }), "too small"},
		{"min idle: no pool cap to exceed", mutate(func(c *Config) { c.Pools[0].MinIdle = 3 }), ""},
		{"legacy pool max is ignored, not an error", mutate(func(c *Config) { c.Pools[0].LegacyMaxRunners = -1 }), ""},
		{"negative min", mutate(func(c *Config) { c.Pools[0].MinIdle = -1 }), "must not be negative"},
		{"blank label", mutate(func(c *Config) { c.Pools[0].Labels = []string{" "} }), "labels must not be blank"},
		{"bad listen", mutate(func(c *Config) { c.Controller.Listen = "nope" }), "controller.listen"},
		{"bad metrics", mutate(func(c *Config) { c.Observability.MetricsListen = "nope" }), "metrics_listen"},
		{"overcommit <1", mutate(func(c *Config) { c.Node.CPUOvercommit = 0.5 }), "cpu_overcommit"},
		{"negative max node", mutate(func(c *Config) { c.Node.MaxRunners = -1 }), "node.max_runners"},
		{"negative reserve", mutate(func(c *Config) { c.Node.Reserve.CPU = -1 }), "node.reserve"},
		{"bad runtime", mutate(func(c *Config) { c.Executors.Container.Runtime = "lxc" }), "container.runtime"},
		{"negative grace", mutate(func(c *Config) { c.Runner.StopGrace = -1 }), "durations"},
		{"empty data dir", mutate(func(c *Config) { c.DataDir = "" }), "data_dir"},
		{"agent needs controller", mutate(func(c *Config) { c.Mode = ModeAgent }), "agent.controller"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.cfg.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want %q in error, got %v", tt.want, err)
			}

			var ve *ValidationError
			if !errors.As(err, &ve) || len(ve.Issues) == 0 {
				t.Fatalf("want *ValidationError, got %T", err)
			}
		})
	}
}

func TestAgentModeSkipsPoolValidation(t *testing.T) {
	t.Parallel()

	c := mustParse(t, "mode: agent\nagent:\n  controller: 10.0.0.1:7443\n")
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateReportsAllIssues(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML)
	c.Mode = "x"
	c.Log.Level = "y"

	var ve *ValidationError
	if !errors.As(c.Validate(), &ve) || len(ve.Issues) != 2 {
		t.Fatalf("want 2 issues, got %v", ve)
	}
}

func TestLoadAndEnv(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	env := map[string]string{"BAREMETAL_LOG_LEVEL": "debug", "BAREMETAL_NODE_NAME": "n1", "BAREMETAL_GITHUB_URL": "https://github.com/o/r"}
	c.ApplyEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })

	if c.Log.Level != "debug" || c.Node.Name != "n1" || c.GitHub.URL != "https://github.com/o/r" {
		t.Fatalf("env not applied: %+v", c)
	}

	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("want error for missing file")
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML)

	out, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}

	c2, err := Parse(out)
	if err != nil {
		t.Fatalf("re-parse: %v\n%s", err, out)
	}

	if err := c2.Validate(); err != nil {
		t.Fatalf("re-validate: %v", err)
	}

	if c2.Pools[0].Runner != c.Pools[0].Runner {
		t.Fatalf("resources changed: %+v vs %+v", c2.Pools[0].Runner, c.Pools[0].Runner)
	}
}

func TestParseGitHubURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in    string
		scope Scope
		slug  string
		err   bool
	}{
		{"https://github.com/euskadi31/baremetal", ScopeRepository, "euskadi31/baremetal", false},
		{"https://github.com/euskadi31/baremetal.git", ScopeRepository, "euskadi31/baremetal", false},
		{"https://github.com/my-org", ScopeOrganization, "my-org", false},
		{"https://github.com/my-org/", ScopeOrganization, "my-org", false},
		{"https://GitHub.com/a/b", ScopeRepository, "a/b", false},
		{"http://github.com/a/b", "", "", true},
		{"https://gitlab.com/a/b", "", "", true},
		{"https://github.com/", "", "", true},
		{"https://github.com/a/b/c", "", "", true},
		{"https://user:pw@github.com/a/b", "", "", true},
		{"https://github.com/a/b?x=1", "", "", true},
		{"https://github.com/a b/c", "", "", true},
		{"https://github.com/a/..", "", "", true},
		{"nonsense", "", "", true},
	}

	for _, tt := range tests {
		got, err := ParseGitHubURL(tt.in)
		if tt.err {
			if err == nil {
				t.Errorf("%q: want error", tt.in)
			}

			continue
		}

		if err != nil || got.Scope != tt.scope || got.Slug() != tt.slug || got.URL != "https://github.com/"+tt.slug {
			t.Errorf("%q: got %+v, %v", tt.in, got, err)
		}
	}
}

func TestEffectiveReserve(t *testing.T) {
	t.Parallel()

	big := resources.Host{CPUs: 8, Memory: 16 * resources.GiB}
	small := resources.Host{CPUs: 2, Memory: 4 * resources.GiB}

	r := NodeConfig{}.EffectiveReserve(big)
	if r.CPU != resources.Cores(1) || r.Memory != 2*resources.GiB || r.Disk != 20*resources.GiB {
		t.Fatalf("big: %+v", r)
	}

	r = NodeConfig{}.EffectiveReserve(small)
	if r.CPU != 500 || r.Memory != resources.GiB {
		t.Fatalf("small: %+v", r)
	}

	// Automatic disk reserve: 20 GiB, at most a fifth of the free disk, at least 1 GiB.
	for free, want := range map[resources.Bytes]resources.Bytes{
		500 * resources.GiB: 20 * resources.GiB,
		14 * resources.GiB:  14 * resources.GiB / 5,
		2 * resources.GiB:   resources.GiB,
	} {
		h := big
		h.DiskFree = free

		if got := (NodeConfig{}).EffectiveReserve(h).Disk; got != want {
			t.Errorf("free %s: reserve %s, want %s", free, got, want)
		}
	}

	r = NodeConfig{Reserve: resources.Reserve{CPU: 3000, Memory: 3 * resources.GiB, Disk: GiB5}}.EffectiveReserve(big)
	if r.CPU != 3000 || r.Memory != 3*resources.GiB || r.Disk != GiB5 {
		t.Fatalf("explicit values must win: %+v", r)
	}
}

const GiB5 = 5 * resources.GiB

func TestDefaultPoolFor(t *testing.T) {
	t.Parallel()

	// A Mac runner reserves the whole offerable CPU, so the node itself runs
	// one at a time; the pool sets no cap.
	mac := DefaultPoolFor(resources.Host{OS: "darwin", Arch: "arm64", CPUs: 10, Memory: 16 * resources.GiB, DiskFree: 200 * resources.GiB}, "baremetal-macos", ExecNative)
	if mac.Runner.CPU != resources.Cores(9) || mac.Runner.Memory > 12*resources.GiB || mac.LegacyMaxRunners != 0 {
		t.Fatalf("mac must default to a single heavy runner: %+v", mac)
	}

	lin := DefaultPoolFor(resources.Host{OS: "linux", Arch: "amd64", CPUs: 16, Memory: 64 * resources.GiB, DiskFree: 500 * resources.GiB}, "baremetal-linux", ExecNative)
	if lin.Runner != (resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 20 * resources.GiB}) || lin.LegacyMaxRunners != 0 {
		t.Fatalf("small slices, no pool cap: %+v", lin)
	}

	c := &Config{Pools: []Pool{mac, lin}}
	c.GitHub.URL = "https://github.com/o/r"
	c.ApplyDefaults()

	if err := c.Validate(); err != nil {
		t.Fatalf("default pools must validate: %v", err)
	}
}

func TestDefaultPaths(t *testing.T) {
	t.Setenv("BAREMETAL_DATA_DIR", "/x/y")
	t.Setenv("BAREMETAL_CONFIG", "")

	if DefaultDataDir() != "/x/y" || DefaultConfigPath() != filepath.Join(filepath.FromSlash("/x/y"), "config.yaml") {
		t.Fatal("env data dir not honored")
	}

	t.Setenv("BAREMETAL_CONFIG", "/etc/bm.yaml")

	if DefaultConfigPath() != "/etc/bm.yaml" {
		t.Fatal("BAREMETAL_CONFIG not honored")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(validYAML))
	f.Add([]byte("version: 1\npools: [{name: a}]"))
	f.Add([]byte("\x00\xff"))

	f.Fuzz(func(_ *testing.T, data []byte) {
		c, err := Parse(data)
		if err != nil {
			return
		}

		// Validate must never panic on anything Parse accepts.
		_ = c.Validate()
	})
}

func FuzzParseGitHubURL(f *testing.F) {
	f.Add("https://github.com/a/b")
	f.Add("https://github.com/")

	f.Fuzz(func(t *testing.T, in string) {
		if tg, err := ParseGitHubURL(in); err == nil && tg.URL == "" {
			t.Fatalf("empty normalized url for %q", in)
		}
	})
}

func TestValidateExecutorSettings(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML)
	c.Pools[0].Executor = ExecUser

	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "executors.user.account") {
		t.Fatalf("user executor without account: %v", err)
	}

	c.Executors.User.Account = "ci"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}

	c.Cache.PersistentPaths = []string{"/tmp/bm/work/cache", ""}

	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "inside node.work_dir") || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("persistent path checks: %v", err)
	}

	c.Cache.PersistentPaths = []string{"/var/cache/go"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateCacheLimits(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	c := mustParse(t, validYAML)
	c.DataDir = filepath.Join(base, "bm")
	c.Node.WorkDir = filepath.Join(c.DataDir, "work")
	c.Runner.CacheDir = filepath.Join(c.DataDir, "cache", "runner")

	cacheDir := filepath.Join(base, "caches", "ci")
	c.Cache.Limits = []CacheLimit{{Path: cacheDir, MaxSize: 60 * resources.GiB}}

	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}

	root := filepath.VolumeName(base) + string(filepath.Separator)

	for _, tc := range []struct {
		limit CacheLimit
		want  string
	}{
		{CacheLimit{Path: cacheDir}, "positive size"},
		{CacheLimit{Path: "caches", MaxSize: resources.GiB}, "absolute path"},
		{CacheLimit{Path: root, MaxSize: resources.GiB}, "root of a file system"},
		{CacheLimit{Path: filepath.Join(c.Node.WorkDir, "x"), MaxSize: resources.GiB}, "inside node.work_dir"},
		{CacheLimit{Path: base, MaxSize: resources.GiB}, "contains data_dir"},
	} {
		c.Cache.Limits = []CacheLimit{tc.limit}

		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: want %q, got %v", tc.limit, tc.want, err)
		}
	}

	c.Cache.Limits = []CacheLimit{{Path: cacheDir, MaxSize: resources.GiB}, {Path: cacheDir + string(filepath.Separator), MaxSize: resources.GiB}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Errorf("duplicate: %v", err)
	}

	if home, err := os.UserHomeDir(); err == nil {
		c.Cache.Limits = []CacheLimit{{Path: home, MaxSize: resources.GiB}}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "home directory") {
			t.Errorf("home: %v", err)
		}
	}

	// A Bazel output base is a build tree, not a cache.
	outputBase := filepath.Join(base, "caches", "bazel-output")
	if err := os.MkdirAll(outputBase, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(outputBase, "DO_NOT_BUILD_HERE"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	c.Cache.Limits = []CacheLimit{{Path: outputBase, MaxSize: resources.GiB}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "a Bazel output base, not a cache") {
		t.Errorf("output base: %v", err)
	}
}

func TestCacheLimitsYAML(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML+"cache:\n  limits:\n    - path: /var/cache/ci\n      max_size: 60GiB\n")
	if len(c.Cache.Limits) != 1 || c.Cache.Limits[0].Path != "/var/cache/ci" || c.Cache.Limits[0].MaxSize != 60*resources.GiB {
		t.Fatalf("%+v", c.Cache.Limits)
	}
}

func TestContainerDefaultsAndValidation(t *testing.T) {
	t.Parallel()

	c := mustParse(t, validYAML)
	c.Pools[0].Executor = ExecContainer
	c.Pools[0].Image = ""
	c.ApplyDefaults()

	if c.Pools[0].Image != DefaultRunnerImage || c.Executors.Container.PullPolicy != "missing" {
		t.Fatalf("defaults: %q %q", c.Pools[0].Image, c.Executors.Container.PullPolicy)
	}

	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		edit func(c *Config)
		want string
	}{
		{"bad pull policy", func(c *Config) { c.Executors.Container.PullPolicy = "sometimes" }, "pull_policy"},
		{"negative pids", func(c *Config) { c.Executors.Container.PidsLimit = -1 }, "pids_limit"},
		{"option-like image", func(c *Config) { c.Pools[0].Image = "--privileged" }, "not a valid image reference"},
		{"spaced image", func(c *Config) { c.Pools[0].Image = "a b" }, "not a valid image reference"},
		{"bad default image", func(c *Config) { c.Executors.Container.Image = "-v" }, "executors.container.image"},
	}

	for _, tt := range tests {
		c := mustParse(t, validYAML)
		c.Pools[0].Executor = ExecContainer
		c.Pools[0].Image = "example.com/runner:1"
		tt.edit(c)

		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want %q", tt.name, err, tt.want)
		}
	}

	// Nested-Docker opt-ins are validated even without a container pool.
	c2 := mustParse(t, validYAML)
	c2.Executors.Container.MountDockerSocket = true
	c2.Executors.Container.PullPolicy = "bogus"

	if err := c2.Validate(); err == nil {
		t.Fatal("opt-in settings must be validated")
	}
}

func TestUserExecutorAccountValidation(t *testing.T) {
	t.Parallel()

	for acct, want := range map[string]string{
		"root": "never run as root", "0": "never run as root", "Administrator": "never run as root",
		"bad name!": "not a valid account name", "a/b": "not a valid account name", "ci-runner": "",
	} {
		c := mustParse(t, validYAML)
		c.Pools[0].Executor = ExecUser
		c.Executors.User.Account = acct

		err := c.Validate()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("account %q: got %v, want %q", acct, err, want)
		}
	}
}

func TestInsideDir(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		p, dir string
		want   bool
	}{
		{"/w", "/w", true},
		{"/w/cache", "/w", true},
		{"/w/cache", "/w/", true},
		{`/w\cache`, "/w", true}, // mixed separators (Windows-style input)
		{"/w/../x", "/w", false},
		{"/work2", "/w", false},
		{"/x/w", "/w", false},
	} {
		if got := insideDir(tc.p, tc.dir); got != tc.want {
			t.Errorf("insideDir(%q, %q) = %v, want %v", tc.p, tc.dir, got, tc.want)
		}
	}
}

// A pools[].max_runners from an earlier release still loads, has no effect,
// and is reported so the operator can remove it.
func TestLegacyPoolMaxRunnersIsReported(t *testing.T) {
	t.Parallel()

	if d := mustParse(t, validYAML).Deprecations(); len(d) != 0 {
		t.Fatalf("no deprecation expected: %v", d)
	}

	c := mustParse(t, validYAML+"    max_runners: 3\n")
	if err := c.Validate(); err != nil {
		t.Fatalf("a legacy max_runners must not fail validation: %v", err)
	}

	d := c.Deprecations()
	if len(d) != 1 || !strings.Contains(d[0], "pools[0].max_runners") || !strings.Contains(d[0], "node.max_runners") {
		t.Fatalf("deprecations %v", d)
	}
}
