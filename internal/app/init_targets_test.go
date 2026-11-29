package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/euskadi31/baremetal/internal/config"
)

func TestInitAddTargets(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()

	if _, err := RunInit(context.Background(), r.deps(), o); err != nil {
		t.Fatalf("%v\n%s", err, r.out)
	}

	cfgPath := filepath.Join(o.DataDir, "config.yaml")
	given := o.TokenFile

	load := func(t *testing.T) *config.Config {
		t.Helper()

		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}

		if err := cfg.Validate(); err != nil {
			t.Fatalf("written config invalid: %v", err)
		}

		return cfg
	}

	t.Run("--yes without --add refuses and explains", func(t *testing.T) {
		other := o
		other.GitHubURL = "https://github.com/other-org"

		_, err := RunInit(context.Background(), r.deps(), other)
		if !errors.Is(err, ErrAborted) || !strings.Contains(err.Error(), "--add") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("add converts the configuration and reuses the default token", func(t *testing.T) {
		r.out.Reset()

		add := o
		add.GitHubURL, add.Add, add.TokenFile = "https://github.com/other-org", true, ""

		res, err := RunInit(context.Background(), r.deps(), add)
		if err != nil {
			t.Fatalf("%v\n%s", err, r.out)
		}

		if !res.ConfigWritten || len(res.RunsOn) != 1 || !strings.Contains(r.out.String(), "Converting") {
			t.Fatalf("%+v\n%s", res, r.out)
		}

		if _, err := os.Stat(cfgPath + ".bak"); err != nil {
			t.Fatal("no backup of the previous configuration")
		}

		cfg := load(t)
		if !cfg.MultiTarget() || cfg.GitHub.URL != "" || len(cfg.Targets) != 2 {
			t.Fatalf("targets: %+v (github.url %q)", cfg.Targets, cfg.GitHub.URL)
		}

		first, second := cfg.Targets[0], cfg.Targets[1]
		if first.Name != "o-r" || first.URL != "https://github.com/o/r" || second.Name != "other-org" || second.URL != "https://github.com/other-org" {
			t.Fatalf("targets: %+v", cfg.Targets)
		}

		// The default (classic, multi-organization) token is shared, not copied.
		if second.Auth.TokenFile != given || first.Auth.TokenFile != given {
			t.Fatalf("auth: %+v / %+v", first.Auth, second.Auth)
		}

		// Every pool serves both targets.
		if len(cfg.PoolsFor("o-r")) != 1 || len(cfg.PoolsFor("other-org")) != 1 {
			t.Fatalf("pools: %+v", cfg.Pools)
		}
	})

	t.Run("add with its own token stores nothing shared", func(t *testing.T) {
		tf := filepath.Join(r.dir, "third-token")
		_ = os.WriteFile(tf, []byte("github_pat_thirdorganizationtoken\n"), 0o600)

		add := o
		add.GitHubURL, add.Add, add.TokenFile = "https://github.com/third-org", true, tf

		if _, err := RunInit(context.Background(), r.deps(), add); err != nil {
			t.Fatalf("%v\n%s", err, r.out)
		}

		cfg := load(t)
		if len(cfg.Targets) != 3 || cfg.Targets[2].Name != "third-org" || cfg.Targets[2].Auth.TokenFile != tf {
			t.Fatalf("targets: %+v", cfg.Targets)
		}

		if cfg.GitHub.Auth.TokenFile != given {
			t.Fatalf("the default credentials changed: %+v", cfg.GitHub.Auth)
		}
	})

	t.Run("re-running for a configured target keeps everything", func(t *testing.T) {
		before, _ := os.ReadFile(cfgPath)

		again := o
		again.GitHubURL, again.Add, again.TokenFile = "https://github.com/other-org", true, ""

		res, err := RunInit(context.Background(), r.deps(), again)
		if err != nil || !res.ConfigKept || res.ConfigWritten {
			t.Fatalf("%+v %v\n%s", res, err, r.out)
		}

		if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
			t.Fatal("configuration rewritten for an already configured target")
		}
	})

	t.Run("interactive confirmation adds", func(t *testing.T) {
		add := o
		add.GitHubURL, add.Yes, add.TokenFile = "https://github.com/fourth-org", false, ""
		r.prompt.confirms = map[string]bool{"another target": true}

		if _, err := RunInit(context.Background(), r.deps(), add); err != nil {
			t.Fatalf("%v\n%s", err, r.out)
		}

		if cfg := load(t); len(cfg.Targets) != 4 {
			t.Fatalf("targets: %+v", cfg.Targets)
		}
	})
}

func TestInitAddRefusals(t *testing.T) {
	r := newInitRig(t)
	o := r.opts()
	o.Add = true

	if _, err := RunInit(context.Background(), r.deps(), o); err == nil || !strings.Contains(err.Error(), "run init without --add first") {
		t.Fatalf("--add without a configuration: %v", err)
	}

	dir := filepath.Join(r.dir, "agent")
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("mode: agent\nagent:\n  controller: ctl:7443\n"), 0o600)

	a := o
	a.DataDir = dir
	a.GitHubURL = "https://github.com/other-org"

	if _, err := RunInit(context.Background(), r.deps(), a); err == nil || !strings.Contains(err.Error(), "agent configuration") {
		t.Fatalf("agent config: %v", err)
	}
}

func TestUniqueTargetNameAndFindTarget(t *testing.T) {
	cfg := &config.Config{Targets: []config.TargetConfig{{Name: "a-b", URL: "https://github.com/a-b"}}}

	if got := uniqueTargetName(cfg, "a-b"); got != "a-b-2" {
		t.Fatalf("got %q", got)
	}

	if got := uniqueTargetName(cfg, ""); got != "target" {
		t.Fatalf("got %q", got)
	}

	if _, ok := findTarget(cfg, config.Target{URL: "https://github.com/A-B"}); !ok {
		t.Fatal("organization names are case-insensitive")
	}
}
