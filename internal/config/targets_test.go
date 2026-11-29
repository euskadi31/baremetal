package config

import (
	"strings"
	"testing"
)

const multiYAML = `
github:
  auth:
    token_file: /secrets/classic
targets:
  - url: https://github.com/Org-A
  - name: beta
    url: https://github.com/org-b/My.Repo
    runner_group: ci
    auth:
      type: pat
  - url: https://github.com/org-c
    auth:
      type: app
      app:
        client_id: Iv1.x
        installation_id: 42
        private_key_file: /secrets/app.pem
pools:
  - name: linux
    os: linux
    arch: amd64
    runner: {cpu: 2, memory: 4GiB, disk: 20GiB}
    max_runners: 2
  - name: mac
    os: darwin
    arch: arm64
    runner: {cpu: 4, memory: 8GiB, disk: 40GiB}
    max_runners: 1
    targets: [org-a]
`

func TestMultiTargetDefaultsAndViews(t *testing.T) {
	cfg, err := Parse([]byte("data_dir: /d\n" + multiYAML))
	if err != nil {
		t.Fatal(err)
	}

	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	if !cfg.MultiTarget() || len(cfg.EffectiveTargets()) != 3 {
		t.Fatalf("targets %+v", cfg.Targets)
	}

	a, b, c := cfg.Targets[0], cfg.Targets[1], cfg.Targets[2]

	// Names derive from the URL; an empty auth block inherits github.auth.
	if a.Name != "org-a" || a.RunnerGroup != "default" || a.Auth != cfg.GitHub.Auth || a.Auth.TokenFile != "/secrets/classic" {
		t.Fatalf("org-a: %+v", a)
	}

	// An own token-based auth without a location gets a private file, never the shared one.
	if b.Name != "beta" || b.RunnerGroup != "ci" || b.Auth.TokenFile != TargetTokenFile("/d", "beta") || b.Auth.TokenEnv != "" {
		t.Fatalf("beta: %+v", b)
	}

	if c.Auth.Type != "app" || c.Auth.App.InstallationID != 42 {
		t.Fatalf("org-c: %+v", c)
	}

	if got := len(cfg.PoolsFor("org-a")); got != 2 {
		t.Fatalf("org-a pools: %d", got)
	}

	if got := cfg.PoolsFor("beta"); len(got) != 1 || got[0].Name != "linux" || got[0].Targets != nil {
		t.Fatalf("beta pools: %+v", got)
	}

	v := cfg.ForTarget(b)
	if v.MultiTarget() || v.GitHub.URL != b.URL || v.GitHub.RunnerGroup != "ci" || v.GitHub.Auth != b.Auth || len(v.Pools) != 1 {
		t.Fatalf("view: %+v", v.GitHub)
	}

	// The view is a copy: the configuration itself is untouched.
	if !cfg.MultiTarget() || len(cfg.Pools) != 2 || cfg.GitHub.URL != "" {
		t.Fatal("ForTarget mutated the configuration")
	}
}

func TestSingleTargetIsUnchanged(t *testing.T) {
	cfg := mustParse(t, validYAML)

	ts := cfg.EffectiveTargets()
	if cfg.MultiTarget() || len(ts) != 1 || ts[0].Name != "" || ts[0].URL != cfg.GitHub.URL || ts[0].Auth != cfg.GitHub.Auth {
		t.Fatalf("%+v", ts)
	}

	if v := cfg.ForTarget(ts[0]); v.GitHub != cfg.GitHub || len(v.Pools) != len(cfg.Pools) {
		t.Fatalf("view %+v", v.GitHub)
	}

	if PoolID("", "linux") != "linux" || PoolID("org-a", "linux") != "org-a/linux" {
		t.Fatal("pool IDs")
	}
}

func TestDeriveTargetName(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/Org-A":          "org-a",
		"https://github.com/o/My.Repo":      "o-my-repo",
		"https://github.com/_under/r":       "under-r",
		"https://github.com/" + long(70):    long(63),
		"http://github.com/insecure":        "",
		"https://example.com/not-github/at": "",
	} {
		if got := DeriveTargetName(in); got != want {
			t.Errorf("DeriveTargetName(%q) = %q, want %q", in, got, want)
		}
	}
}

func long(n int) string { return strings.Repeat("a", n) }

func TestMultiTargetValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want []string
	}{
		"github.url and targets together": {
			yaml: "github:\n  url: https://github.com/x\ntargets:\n  - url: https://github.com/y\n",
			want: []string{"github.url: must be empty when targets is used"},
		},
		"duplicate names and URLs": {
			yaml: "targets:\n  - {name: a, url: https://github.com/x}\n  - {name: a, url: https://github.com/X}\n",
			want: []string{"duplicate target name \"a\"", "duplicate target https://github.com/X"},
		},
		"bad name and URL": {
			yaml: "targets:\n  - {name: Bad/Name, url: https://gitlab.com/x}\n",
			want: []string{"targets[0].name", "targets[0].url"},
		},
		"incomplete own auth": {
			yaml: "targets:\n  - url: https://github.com/x\n    auth: {type: app}\n",
			want: []string{"targets[0].auth.app.client_id", "targets[0].auth.app.installation_id", "targets[0].auth.app.private_key_file"},
		},
		"unknown pool target and orphan target": {
			yaml: "targets:\n  - url: https://github.com/x\n  - url: https://github.com/y\npools_targets: [nope]\n",
			want: []string{"unknown target \"nope\"", "target \"y\" is served by no pool"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			doc := tc.yaml
			poolTargets := ""

			if i := strings.Index(doc, "pools_targets: "); i >= 0 {
				poolTargets = "    targets: " + strings.TrimSpace(doc[i+len("pools_targets: "):]) + "\n"
				doc = doc[:i]
			}

			doc += "pools:\n  - name: linux\n    os: linux\n    arch: amd64\n    runner: {cpu: 1, memory: 1GiB, disk: 1GiB}\n    max_runners: 1\n" + poolTargets

			cfg, err := Parse([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}

			err = cfg.Validate()
			if err == nil {
				t.Fatal("expected a validation error")
			}

			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("missing %q in:\n%v", w, err)
				}
			}
		})
	}

	t.Run("pool targets need the targets list", func(t *testing.T) {
		cfg := mustParse(t, validYAML)
		cfg.Pools[0].Targets = []string{"x"}

		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "only valid with the top-level targets list") {
			t.Fatalf("got %v", err)
		}
	})
}
