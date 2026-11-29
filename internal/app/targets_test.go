package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/observability"
)

func multiCfg(t *testing.T, extra string) *config.Config {
	t.Helper()

	dir := t.TempDir()
	tok := filepath.Join(dir, "tok")
	_ = os.WriteFile(tok, []byte("ghp_classicmultiorgtoken"), 0o600)

	cfg, err := config.Parse([]byte(`
data_dir: ` + dir + `
github:
  auth: {token_file: ` + tok + `}
targets:
  - url: https://github.com/org-a
  - url: https://github.com/org-b/app
pools:
  - {name: linux, os: linux, arch: amd64, executor: native, runner: {cpu: "2", memory: 4GiB, disk: 20GiB}, max_runners: 2}
` + extra))
	if err != nil {
		t.Fatal(err)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	return cfg
}

func TestGitHubTargetsBuildsOneClientPerTarget(t *testing.T) {
	t.Parallel()

	cfg := multiCfg(t, "")

	ts, err := GitHubTargets(cfg, BuildInfo{Version: "test"}, slog.New(slog.DiscardHandler), observability.NewRedactor())
	if err != nil {
		t.Fatal(err)
	}

	if len(ts) != 2 || ts[0].Name != "org-a" || ts[0].Target.Scope != config.ScopeOrganization ||
		ts[1].Name != "org-b-app" || ts[1].Target.Repo != "app" || ts[0].GitHub == nil || ts[1].GitHub == nil {
		t.Fatalf("%+v", ts)
	}

	if len(ts[0].Pools) != 1 || ts[0].Pools[0].Name != "linux" {
		t.Fatalf("pools %+v", ts[0].Pools)
	}

	cc := controllerConfig(cfg, BuildInfo{Version: "v"}, ts)
	if len(cc.Targets) != 2 || cc.Version != "v" {
		t.Fatalf("%+v", cc)
	}

	if got := targetURLs(ts); len(got) != 2 || got[1] != "https://github.com/org-b/app" {
		t.Fatalf("%v", got)
	}

	// Missing credentials name the target they belong to.
	bad := multiCfg(t, "")
	bad.Targets[1].Auth = config.AuthConfig{Type: "pat", TokenFile: filepath.Join(t.TempDir(), "missing")}

	if _, err := GitHubTargets(bad, BuildInfo{}, slog.New(slog.DiscardHandler), observability.NewRedactor()); err == nil || !strings.Contains(err.Error(), `target "org-b-app"`) {
		t.Fatalf("got %v", err)
	}
}

func TestGuardPublicReposChecksEveryTarget(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	// org-b/app is a repository target served by a native pool. Its
	// visibility is checked with that target's own credentials; here the
	// token is fake, so visibility is unknown and the guard only warns.
	if err := guardPublicRepos(context.Background(), multiCfg(t, ""), log); err != nil {
		t.Fatalf("unknown visibility must not block: %v", err)
	}

	// A bad URL in any target fails closed.
	cfg := multiCfg(t, "")
	cfg.Targets[1].URL = "nonsense"

	if err := guardPublicRepos(context.Background(), cfg, log); err == nil {
		t.Fatal("expected an error for an invalid target URL")
	}
}

func TestDoctorChecksEveryTarget(t *testing.T) {
	t.Parallel()

	env := goodEnv(t)
	env.Cfg = multiCfg(t, "")

	var seen []string

	env.GitHub = func(c *config.Config) (DoctorChecker, error) {
		seen = append(seen, c.GitHub.URL)

		if c.GitHub.URL == "https://github.com/org-b/app" {
			return nil, errors.New("boom")
		}

		return fakeChecker{}, nil
	}

	rs := RunDoctor(context.Background(), env)

	if len(seen) != 2 {
		t.Fatalf("targets checked: %v", seen)
	}

	if r := byName(rs, "github credentials (org-a)"); r == nil || r.Status != StatusOK {
		t.Fatalf("org-a: %+v", r)
	}

	if r := byName(rs, "github credentials (org-b-app)"); r == nil || r.Status != StatusFail {
		t.Fatalf("org-b-app: %+v", r)
	}

	n := 0

	for _, r := range rs {
		if r.Name == "github connectivity" {
			n++
		}
	}

	if n != 1 {
		t.Fatalf("connectivity checked %d times, want once", n)
	}
}
