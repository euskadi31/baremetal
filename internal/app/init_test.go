package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/test/fakegithub"
)

type fakePrompt struct {
	answers  map[string]string // substring of question → answer
	confirms map[string]bool
	secret   string
	asked    []string
}

func (f *fakePrompt) Ask(q, def string) (string, error) {
	f.asked = append(f.asked, q)

	for k, v := range f.answers {
		if strings.Contains(q, k) {
			return v, nil
		}
	}

	return def, nil
}

func (f *fakePrompt) Confirm(q string, def bool) (bool, error) {
	f.asked = append(f.asked, q)

	for k, v := range f.confirms {
		if strings.Contains(q, k) {
			return v, nil
		}
	}

	return def, nil
}

func (f *fakePrompt) Secret(q string) (string, error) {
	f.asked = append(f.asked, q)

	if f.secret == "" {
		return "", errors.New("no input")
	}

	return f.secret, nil
}

type fakeDist struct{ calls int }

func (f *fakeDist) Ensure(_ context.Context, goos, goarch, _ string) (*runner.Distribution, error) {
	f.calls++

	return &runner.Distribution{Tag: "v9.9.9", OS: goos, Arch: goarch}, nil
}

func linuxHost() resources.Host {
	return resources.Host{OS: "linux", Arch: "amd64", CPUs: 16, Memory: 32 * resources.GiB, DiskFree: 400 * resources.GiB}
}

func macHost() resources.Host {
	return resources.Host{OS: "darwin", Arch: "arm64", CPUs: 10, Memory: 16 * resources.GiB, DiskFree: 200 * resources.GiB}
}

func TestChooseExecutor(t *testing.T) {
	t.Parallel()

	okAll := map[string]error{"native": nil, "container": nil, "user": nil}
	noDocker := map[string]error{"native": nil, "container": errors.New("docker not running")}
	nativeOnly := map[string]error{"native": nil}

	tests := []struct {
		name, goos, req string
		avail           map[string]error
		want            string
		wantNote        bool
		wantErr         string
	}{
		{"linux prefers container", "linux", "", okAll, "container", true, ""},
		{"linux falls back to native with explanation", "linux", "", noDocker, "native", true, ""},
		{"linux native only build", "linux", "", nativeOnly, "native", true, ""},
		{"mac native", "darwin", "", okAll, "native", false, ""},
		{"windows native", "windows", "", nativeOnly, "native", false, ""},
		{"explicit native", "linux", "native", okAll, "native", false, ""},
		{"explicit container unavailable is an error, not a fallback", "linux", "container", noDocker, "", false, "docker not running"},
		{"explicit container not built", "linux", "container", nativeOnly, "", false, "not available in this build"},
		{"reserved microvm", "linux", "microvm", okAll, "", false, "reserved for a future release"},
		{"unknown", "linux", "wasm", okAll, "", false, "unknown executor"},
		{"nothing usable", "linux", "", map[string]error{"native": errors.New("boom")}, "", false, "no usable executor"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, note, err := ChooseExecutor(tt.goos, tt.req, tt.avail)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v", err)
				}

				return
			}

			if err != nil || got != tt.want || (note != "") != tt.wantNote {
				t.Fatalf("got %q %q %v", got, note, err)
			}
		})
	}
}

func TestBuildInitConfig(t *testing.T) {
	t.Parallel()

	target, _ := config.ParseGitHubURL("https://github.com/o/r")
	avail := map[string]error{"native": nil}

	t.Run("macOS defaults to one heavy native runner", func(t *testing.T) {
		t.Parallel()

		cfg, notes, err := BuildInitConfig(ConfigInputs{Target: target, DataDir: "/d", GOOS: "darwin", Host: macHost(), Executors: avail})
		if err != nil {
			t.Fatal(err)
		}

		p := cfg.Pools[0]
		if p.Name != "baremetal-macos" || p.Executor != "native" || p.LegacyMaxRunners != 0 || cfg.Node.MaxRunners != 0 || p.Labels[0] != "baremetal-macos" {
			t.Fatalf("%+v", p)
		}

		if len(cfg.Executors.Native.ExtraPath) == 0 || len(notes) == 0 {
			t.Fatalf("expected PATH help and note: %+v %v", cfg.Executors.Native, notes)
		}

		if cfg.Mode != config.ModeStandalone || cfg.GitHub.URL != target.URL {
			t.Fatalf("%+v", cfg)
		}
	})

	t.Run("linux container sets image", func(t *testing.T) {
		t.Parallel()

		cfg, _, err := BuildInitConfig(ConfigInputs{Target: target, DataDir: "/d", GOOS: "linux", Host: linuxHost(), Executors: map[string]error{"native": nil, "container": nil}})
		if err != nil || cfg.Pools[0].Executor != "container" || cfg.Pools[0].Image != DefaultContainerImage {
			t.Fatalf("%+v %v", cfg.Pools[0], err)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		t.Parallel()

		cfg, _, err := BuildInitConfig(ConfigInputs{Target: target, DataDir: "/d", GOOS: "linux", Host: linuxHost(), Executors: avail, PoolName: "ci-linux", MaxRunners: 2, AllowNativePublic: true})
		if err != nil || cfg.Pools[0].Name != "ci-linux" || cfg.Node.MaxRunners != 2 || cfg.Pools[0].LegacyMaxRunners != 0 || !cfg.Security.AllowNativeOnPublicRepo {
			t.Fatalf("%+v %v", cfg, err)
		}
	})

	t.Run("invalid pool name is reported", func(t *testing.T) {
		t.Parallel()

		_, _, err := BuildInitConfig(ConfigInputs{Target: target, DataDir: "/d", GOOS: "linux", Host: linuxHost(), Executors: avail, PoolName: "Bad Name"})
		var ve *config.ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no secrets in generated YAML", func(t *testing.T) {
		t.Parallel()

		cfg, _, _ := BuildInitConfig(ConfigInputs{Target: target, DataDir: "/d", GOOS: "linux", Host: linuxHost(), Executors: avail,
			Auth: config.AuthConfig{Type: "pat", TokenFile: "/d/secrets/github-token"}})
		out, _ := cfg.Marshal()

		if strings.Contains(string(out), "ghp_") || !strings.Contains(string(out), "token_file: /d/secrets/github-token") {
			t.Fatalf("%s", out)
		}
	})
}

func TestPoolNameAndSnippetAndGuidance(t *testing.T) {
	t.Parallel()

	for goos, want := range map[string]string{"darwin": "baremetal-macos", "linux": "baremetal-linux", "windows": "baremetal-windows"} {
		if PoolNameFor(goos) != want {
			t.Errorf("%s → %s", goos, PoolNameFor(goos))
		}
	}

	// The printed example must be a valid workflow targeting the scale set.
	var wf struct {
		Name string `yaml:"name"`
		On   any    `yaml:"on"`
		Jobs map[string]struct {
			RunsOn string `yaml:"runs-on"`
			Steps  []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}

	if err := yaml.Unmarshal([]byte(WorkflowSnippet("baremetal-macos")), &wf); err != nil {
		t.Fatal(err)
	}

	if wf.Jobs["hello"].RunsOn != "baremetal-macos" || len(wf.Jobs["hello"].Steps) != 1 || !strings.Contains(wf.Jobs["hello"].Steps[0].Run, "runner.name") {
		t.Fatalf("%+v", wf)
	}

	repo, _ := config.ParseGitHubURL("https://github.com/o/r")
	org, _ := config.ParseGitHubURL("https://github.com/acme")

	if g := PermissionGuidance(repo); !strings.Contains(g, `scope "repo"`) || !strings.Contains(g, "Administration") {
		t.Fatal(g)
	}

	if u := TokenURL(org); !strings.Contains(u, "organization_self_hosted_runners=write") || !strings.Contains(u, "target_name="+org.Owner) ||
		!strings.Contains(u, "expires_in=366") || strings.Contains(u, "administration=") {
		t.Fatalf("org token URL: %s", u)
	}

	if u := TokenURL(repo); !strings.Contains(u, "administration=write") || !strings.Contains(u, "target_name="+repo.Owner) || strings.Contains(u, "organization_") {
		t.Fatalf("repo token URL: %s", u)
	}

	// Neutral: no suggested name, and nothing identifying in the description.
	for _, raw := range []string{"https://github.com/acme-corp", "https://github.com/acme-corp/secret-repo"} {
		tg, _ := config.ParseGitHubURL(raw)
		u, _ := url.Parse(TokenURL(tg))
		if q := u.Query(); q.Has("name") || strings.Contains(q.Get("description"), "acme") || strings.Contains(q.Get("description"), "secret") || q.Get("target_name") != "acme-corp" {
			t.Fatalf("token URL must stay neutral: %s", u)
		}
	}

	if g := PermissionGuidance(org); !strings.Contains(g, "admin:org") || !strings.Contains(g, "Self-hosted runners") || !strings.Contains(g, TokenURL(org)) {
		t.Fatal(g)
	}
}

// ---- end to end against the fake GitHub service (real SDK adapter) ----

type initRig struct {
	t       *testing.T
	gh      *fakegithub.Server
	dir     string
	dist    *fakeDist
	out     *bytes.Buffer
	prompt  *fakePrompt
	env     map[string]string
	vis     github.Visibility
	visErr  error
	svcCall []bool
	connErr error
	checkFn func() error
}

func newInitRig(t *testing.T) *initRig {
	t.Helper()

	r := &initRig{t: t, gh: fakegithub.New("o", "r"), dir: t.TempDir(), dist: &fakeDist{}, out: &bytes.Buffer{}, prompt: &fakePrompt{}, env: map[string]string{}, vis: github.VisibilityPrivate}
	t.Cleanup(r.gh.Close)

	return r
}

func (r *initRig) deps() InitDeps {
	return InitDeps{
		Out: r.out, Prompt: r.prompt, GOOS: "linux",
		Getenv:         func(k string) string { return r.env[k] },
		Host:           func(string) (resources.Host, error) { return linuxHost(), nil },
		ExecutorChecks: func(context.Context, *config.Config) map[string]error { return map[string]error{"native": nil} },
		GHCLIToken:     nil,
		NewGitHub: func(*config.Config, string) (InitGitHub, error) {
			c, err := github.New(github.Config{URL: r.gh.ConfigURL(), Token: "pat-for-tests"})
			if err != nil {
				return nil, err
			}

			if r.checkFn != nil {
				return &wrapGH{InitGitHub: c, check: r.checkFn}, nil
			}

			return c, nil
		},
		Visibility: func(context.Context, string, config.Target) (github.Visibility, error) { return r.vis, r.visErr },
		Dist:       func(*config.Config) DistEnsurer { return r.dist },
		InstallService: func(_ context.Context, _ *config.Config, _ string, start bool) error {
			r.svcCall = append(r.svcCall, start)

			return nil
		},
		WaitConnected: func(context.Context, *config.Config) error { return r.connErr },
	}
}

type wrapGH struct {
	InitGitHub
	check func() error
}

func (w *wrapGH) Check(ctx context.Context, n []string) error {
	if err := w.check(); err != nil {
		return err
	}

	return w.InitGitHub.Check(ctx, n)
}

func (r *initRig) opts() InitOptions {
	tf := filepath.Join(r.dir, "given-token")
	_ = os.WriteFile(tf, []byte("ghp_supersecrettokenvalue1234567890\n"), 0o600)

	return InitOptions{GitHubURL: "https://github.com/o/r", DataDir: filepath.Join(r.dir, "data"), TokenFile: tf, Yes: true, NoService: true}
}

func TestInitEndToEndIdempotent(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()

	res, err := RunInit(context.Background(), r.deps(), o)
	if err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}

	cfgPath := filepath.Join(o.DataDir, "config.yaml")

	// Config is valid, written 0600, and contains no secret.
	cfg, err := config.Load(cfgPath)
	if err != nil || cfg.Validate() != nil {
		t.Fatalf("written config invalid: %v %v", err, cfg.Validate())
	}

	raw, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(raw), "supersecret") {
		t.Fatal("token leaked into the YAML")
	}

	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(cfgPath); fi.Mode().Perm() != 0o600 {
			t.Fatalf("config mode %v", fi.Mode().Perm())
		}
	}

	if !res.ConfigWritten || res.ConfigKept || res.TokenSaved || r.dist.calls != 1 {
		t.Fatalf("%+v dist=%d", res, r.dist.calls)
	}

	snap := r.gh.Snapshot()
	id := snap.ScaleSets["baremetal-linux"]

	if id == 0 || strings.Join(snap.Labels["baremetal-linux"], ",") != "baremetal-linux" {
		t.Fatalf("scale set not created: %+v", snap)
	}

	if len(res.RunsOn) != 1 || res.RunsOn[0] != "baremetal-linux" {
		t.Fatalf("%v", res.RunsOn)
	}

	for _, want := range []string{"runs-on: baremetal-linux", "baremetal status", "Connected"} {
		if want == "Connected" {
			continue // no service in this run
		}

		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, r.out)
		}
	}

	// Run again: nothing is duplicated, the config is kept, the same scale set is reused.
	r.out.Reset()

	res2, err := RunInit(context.Background(), r.deps(), o)
	if err != nil {
		t.Fatal(err)
	}

	if !res2.ConfigKept || res2.ConfigWritten {
		t.Fatalf("second run must keep the config: %+v", res2)
	}

	snap2 := r.gh.Snapshot()
	if len(snap2.ScaleSets) != 1 || snap2.ScaleSets["baremetal-linux"] != id {
		t.Fatalf("scale set duplicated or changed: %+v", snap2.ScaleSets)
	}

	if _, err := os.Stat(cfgPath + ".bak"); err == nil {
		t.Fatal("no backup expected when nothing changed")
	}
}

func TestInitStoresTokenAndReusesIt(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()
	o.TokenFile = ""
	r.env["BAREMETAL_GITHUB_TOKEN"] = "ghp_fromenvvaluevaluevalue123456"

	res, err := RunInit(context.Background(), r.deps(), o)
	if err != nil {
		t.Fatal(err)
	}

	tokPath := filepath.Join(o.DataDir, "secrets", "github-token")

	if !res.TokenSaved {
		t.Fatal("token should have been stored")
	}

	if fi, err := os.Stat(tokPath); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("token file: %v %v", fi, err)
	}

	if b, _ := os.ReadFile(filepath.Join(o.DataDir, "config.yaml")); strings.Contains(string(b), "fromenvvalue") {
		t.Fatal("token in YAML")
	}

	// Second run, no env var and non-interactive: the stored token is reused.
	delete(r.env, "BAREMETAL_GITHUB_TOKEN")

	res2, err := RunInit(context.Background(), r.deps(), o)
	if err != nil || res2.TokenSaved {
		t.Fatalf("%+v %v", res2, err)
	}
}

func TestInitCredentialSources(t *testing.T) {
	t.Run("non-interactive without credentials explains how", func(t *testing.T) {
		r := newInitRig(t)
		o := r.opts()
		o.TokenFile = ""

		_, err := RunInit(context.Background(), r.deps(), o)
		if err == nil || !strings.Contains(err.Error(), "--token-file") || !strings.Contains(err.Error(), `scope "repo"`) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("prompt for a PAT with instructions", func(t *testing.T) {
		r := newInitRig(t)
		o := r.opts()
		o.TokenFile, o.Yes = "", false
		r.prompt.secret = "ghp_typedbyuservaluevalue1234567"

		res, err := RunInit(context.Background(), r.deps(), o)
		if err != nil || !res.TokenSaved {
			t.Fatalf("%+v %v", res, err)
		}

		if !strings.Contains(r.out.String(), "Administration") {
			t.Fatalf("permission instructions missing:\n%s", r.out)
		}
	})

	t.Run("gh token is only offered, and used only after consent", func(t *testing.T) {
		for _, consent := range []bool{false, true} {
			r := newInitRig(t)
			o := r.opts()
			o.TokenFile, o.Yes = "", false
			r.prompt.confirms = map[string]bool{"GitHub CLI": consent}
			r.prompt.secret = "ghp_fallbackpromptvaluevalue123456"

			d := r.deps()
			d.GHCLIToken = func(context.Context) (string, error) { return "gho_clitokenvaluevaluevalue1234567", nil }

			if _, err := RunInit(context.Background(), d, o); err != nil {
				t.Fatal(err)
			}

			asked := false

			for _, q := range r.prompt.asked {
				if strings.Contains(q, "GitHub CLI") {
					asked = true
				}
			}

			stored, _ := os.ReadFile(filepath.Join(o.DataDir, "secrets", "github-token"))
			if !asked {
				t.Fatal("gh login must be offered")
			}

			if consent != strings.Contains(string(stored), "gho_clitoken") {
				t.Fatalf("consent=%v but stored token is %q", consent, stored)
			}
		}
	})

	t.Run("gh token is never used with --yes", func(t *testing.T) {
		r := newInitRig(t)
		o := r.opts()
		o.TokenFile = ""

		d := r.deps()
		d.GHCLIToken = func(context.Context) (string, error) { return "gho_clitokenvaluevaluevalue1234567", nil }

		if _, err := RunInit(context.Background(), d, o); err == nil {
			t.Fatal("must not silently reuse the gh token")
		}
	})

	t.Run("token env must be set", func(t *testing.T) {
		r := newInitRig(t)
		o := r.opts()
		o.TokenFile, o.TokenEnv, o.NoService = "", "MY_TOKEN", false

		if _, err := RunInit(context.Background(), r.deps(), o); err == nil || !strings.Contains(err.Error(), "MY_TOKEN") {
			t.Fatalf("%v", err)
		}

		r.env["MY_TOKEN"] = "ghp_envtokenvaluevaluevalue123456"

		res, err := RunInit(context.Background(), r.deps(), o)
		if err != nil || res.TokenSaved || res.Config.GitHub.Auth.TokenEnv != "MY_TOKEN" {
			t.Fatalf("%+v %v", res, err)
		}

		if !strings.Contains(r.out.String(), "does not inherit your shell environment") {
			t.Fatal("must warn that services do not see the shell environment")
		}
	})

	t.Run("github app flags must come together", func(t *testing.T) {
		r := newInitRig(t)
		o := r.opts()
		o.TokenFile, o.AppClientID = "", "Iv1.abc"

		if _, err := RunInit(context.Background(), r.deps(), o); err == nil || !strings.Contains(err.Error(), "together") {
			t.Fatalf("%v", err)
		}

		o.AppInstallationID, o.AppPrivateKeyFile = 7, filepath.Join(r.dir, "missing.pem")
		if _, err := RunInit(context.Background(), r.deps(), o); err == nil {
			t.Fatal("missing key file")
		}

		key := filepath.Join(r.dir, "app.pem")
		_ = os.WriteFile(key, []byte("pem"), 0o600)
		o.AppPrivateKeyFile = key

		res, err := RunInit(context.Background(), r.deps(), o)
		if err != nil || res.Config.GitHub.Auth.Type != "app" || res.Config.GitHub.Auth.App.InstallationID != 7 {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

func TestInitAuthFailureGivesGuidance(t *testing.T) {
	r := newInitRig(t)
	r.checkFn = func() error { return fmt.Errorf("probe: %w", github.ErrAuth) }

	_, err := RunInit(context.Background(), r.deps(), r.opts())
	if !errors.Is(err, github.ErrAuth) || !strings.Contains(err.Error(), "Administration") {
		t.Fatalf("%v", err)
	}

	// Nothing was written or registered on failure.
	if _, statErr := os.Stat(filepath.Join(r.dir, "data", "config.yaml")); statErr == nil {
		t.Fatal("config must not be written when verification fails")
	}

	if len(r.gh.Snapshot().ScaleSets) != 0 {
		t.Fatal("scale set must not be created when verification fails")
	}

	r.checkFn = func() error { return errors.New("network down") }
	if _, err := RunInit(context.Background(), r.deps(), r.opts()); err == nil || errors.Is(err, github.ErrAuth) {
		t.Fatalf("%v", err)
	}
}

func TestInitExistingConfigHandling(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()

	if _, err := RunInit(context.Background(), r.deps(), o); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(o.DataDir, "config.yaml")
	other := o
	other.GitHubURL = "https://github.com/o/other"

	t.Run("different target needs --force or confirmation", func(t *testing.T) {
		_, err := RunInit(context.Background(), r.deps(), other)
		if !errors.Is(err, ErrAborted) {
			t.Fatalf("got %v", err)
		}

		if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), "github.com/o/r") {
			t.Fatal("config was overwritten without consent")
		}
	})

	t.Run("force replaces and keeps a backup", func(t *testing.T) {
		old, _ := os.ReadFile(cfgPath)
		other.Force = true

		res, err := RunInit(context.Background(), r.deps(), other)
		if err != nil || !res.ConfigWritten {
			t.Fatalf("%+v %v", res, err)
		}

		bak, err := os.ReadFile(cfgPath + ".bak")
		if err != nil || !bytes.Equal(bak, old) {
			t.Fatalf("backup missing or wrong: %v", err)
		}

		if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), "github.com/o/other") {
			t.Fatal("not replaced")
		}
	})

	t.Run("interactive: declining to add, then confirming, replaces", func(t *testing.T) {
		third := o
		third.GitHubURL, third.Yes = "https://github.com/o/third", false
		r.prompt.confirms = map[string]bool{"another target": false, "Replace the configuration": true}

		if _, err := RunInit(context.Background(), r.deps(), third); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.Load(cfgPath)
		if err != nil || cfg.MultiTarget() || cfg.GitHub.URL != "https://github.com/o/third" {
			t.Fatalf("not replaced: %+v %v", cfg, err)
		}
	})

	t.Run("unreadable config is not clobbered", func(t *testing.T) {
		bad := o
		bad.DataDir = filepath.Join(r.dir, "data2")
		_ = os.MkdirAll(bad.DataDir, 0o700)
		_ = os.WriteFile(filepath.Join(bad.DataDir, "config.yaml"), []byte("bogus_key: 1\n"), 0o600)

		_, err := RunInit(context.Background(), r.deps(), bad)
		if err == nil || !strings.Contains(err.Error(), "unreadable") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestInitPublicRepoGate(t *testing.T) {
	t.Run("yes without acknowledgment is refused", func(t *testing.T) {
		r := newInitRig(t)
		r.vis = github.VisibilityPublic

		_, err := RunInit(context.Background(), r.deps(), r.opts())
		if !errors.Is(err, ErrAborted) || !strings.Contains(r.out.String(), "PUBLIC") {
			t.Fatalf("%v\n%s", err, r.out)
		}

		if len(r.gh.Snapshot().ScaleSets) != 0 {
			t.Fatal("nothing may be registered before the acknowledgment")
		}
	})

	t.Run("flag acknowledges", func(t *testing.T) {
		r := newInitRig(t)
		r.vis = github.VisibilityPublic
		o := r.opts()
		o.AllowNativePublic = true

		res, err := RunInit(context.Background(), r.deps(), o)
		if err != nil || !res.Config.Security.AllowNativeOnPublicRepo {
			t.Fatalf("%v", err)
		}

		cfg, _ := config.Load(filepath.Join(o.DataDir, "config.yaml"))
		if !cfg.Security.AllowNativeOnPublicRepo {
			t.Fatal("acknowledgment must be persisted")
		}
	})

	t.Run("typed confirmation", func(t *testing.T) {
		for _, typed := range []string{"o/r", "yes"} {
			r := newInitRig(t)
			r.vis = github.VisibilityPublic
			o := r.opts()
			o.Yes = false
			r.prompt.answers = map[string]string{"type the repository name": typed}

			_, err := RunInit(context.Background(), r.deps(), o)
			if (typed == "o/r") != (err == nil) {
				t.Fatalf("typed %q → %v", typed, err)
			}
		}
	})

	t.Run("container executor needs no acknowledgment", func(t *testing.T) {
		r := newInitRig(t)
		r.vis = github.VisibilityPublic
		d := r.deps()
		d.ExecutorChecks = func(context.Context, *config.Config) map[string]error {
			return map[string]error{"native": nil, "container": nil}
		}

		if _, err := RunInit(context.Background(), d, r.opts()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("visibility unknown only warns", func(t *testing.T) {
		r := newInitRig(t)
		r.visErr = errors.New("rate limited")

		if _, err := RunInit(context.Background(), r.deps(), r.opts()); err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(r.out.String(), "could not determine whether") {
			t.Fatal("must tell the user the check was skipped")
		}
	})

	t.Run("org scope is never checked for visibility", func(t *testing.T) {
		r := newInitRig(t)
		r.vis = github.VisibilityPublic
		o := r.opts()
		o.GitHubURL = "https://github.com/acme"

		res, err := RunInit(context.Background(), r.deps(), o)
		if err != nil || !strings.Contains(r.out.String(), "organization-wide") && !strings.Contains(r.out.String(), "whole organization") {
			t.Fatalf("%v\n%s", err, r.out)
		}

		_ = res
	})
}

func TestInitServiceAndConnection(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()
	o.NoService = false

	res, err := RunInit(context.Background(), r.deps(), o)
	if err != nil || !res.ServiceInstalled || !res.Connected || len(r.svcCall) != 1 || !r.svcCall[0] {
		t.Fatalf("%+v %v %v", res, err, r.svcCall)
	}

	// --no-start installs without starting or waiting.
	r2 := newInitRig(t)
	o2 := r2.opts()
	o2.NoService, o2.NoStart = false, true

	res2, err := RunInit(context.Background(), r2.deps(), o2)
	if err != nil || !res2.ServiceInstalled || res2.Connected || r2.svcCall[0] {
		t.Fatalf("%+v %v", res2, err)
	}

	// A connection timeout is a warning, not a failure of init.
	r3 := newInitRig(t)
	r3.connErr = errors.New("controller did not connect")
	o3 := r3.opts()
	o3.NoService = false

	res3, err := RunInit(context.Background(), r3.deps(), o3)
	if err != nil || res3.Connected || !strings.Contains(r3.out.String(), "baremetal logs") {
		t.Fatalf("%+v %v", res3, err)
	}
}

func TestInitRejectsBadInput(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()
	o.GitHubURL = "https://gitlab.com/x/y"

	if _, err := RunInit(context.Background(), r.deps(), o); err == nil {
		t.Fatal("non-GitHub URL")
	}

	o = r.opts()
	o.Executor = "microvm"

	if _, err := RunInit(context.Background(), r.deps(), o); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("%v", err)
	}
}

func TestDefaultExecutorChecksAndGHCLI(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	cfg.ApplyDefaults()

	got := DefaultExecutorChecks(context.Background(), cfg)
	if err, ok := got["native"]; !ok || err != nil {
		t.Fatalf("%v", got)
	}

	// Without gh on PATH it errors instead of panicking.
	t.Setenv("PATH", t.TempDir())

	if _, err := GHCLIToken(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}
