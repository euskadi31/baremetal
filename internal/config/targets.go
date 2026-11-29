package config

import (
	"slices"
	"strings"
)

// MultiTarget reports whether the configuration lists its GitHub targets in
// the top-level targets list (several organizations or repositories served by
// one fleet) rather than in the single github block.
func (c *Config) MultiTarget() bool { return len(c.Targets) > 0 }

// EffectiveTargets returns every GitHub target this configuration serves. A
// single-target configuration yields one unnamed target built from github.
func (c *Config) EffectiveTargets() []TargetConfig {
	if !c.MultiTarget() {
		return []TargetConfig{{URL: c.GitHub.URL, RunnerGroup: c.GitHub.RunnerGroup, Auth: c.GitHub.Auth}}
	}

	return slices.Clone(c.Targets)
}

// PoolsFor returns the pools that serve the named target: those whose targets
// list is empty (every target) or contains it. The returned pools keep their
// configured names, which are also their scale set names.
func (c *Config) PoolsFor(target string) []Pool {
	var out []Pool

	for _, p := range c.Pools {
		if len(p.Targets) == 0 || slices.Contains(p.Targets, target) {
			p.Targets = nil
			out = append(out, p)
		}
	}

	return out
}

// ForTarget returns a single-target view of c for t: github holds t's URL,
// runner group and credentials, and pools are the ones serving t. It lets code
// written for one target (GitHub client, credential checks, the public
// repository guard, scale set cleanup) run once per target. The view shares
// maps and slices with c and must be treated as read-only.
func (c *Config) ForTarget(t TargetConfig) *Config {
	cp := *c
	cp.GitHub = GitHubConfig{URL: t.URL, RunnerGroup: t.RunnerGroup, Auth: t.Auth}
	cp.Targets = nil
	cp.Pools = c.PoolsFor(t.Name)

	return &cp
}

// PoolID is the controller's identifier for the pool named pool serving
// target: the plain pool name for the single unnamed target (so single-target
// state is unchanged), "<target>/<pool>" otherwise. Neither target nor pool
// names may contain "/", so IDs never collide.
func PoolID(target, pool string) string {
	if target == "" {
		return pool
	}

	return target + "/" + pool
}

// DeriveTargetName proposes a target name from a GitHub URL: the lowercased
// owner for an organization, "owner-repo" for a repository. It returns "" for
// an invalid URL (validation reports the URL itself).
func DeriveTargetName(rawURL string) string {
	t, err := ParseGitHubURL(rawURL)
	if err != nil {
		return ""
	}

	name := t.Owner
	if t.Repo != "" {
		name += "-" + t.Repo
	}

	name = strings.ToLower(name)

	b := []byte(name)
	for i, ch := range b {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
			b[i] = '-'
		}
	}

	name = strings.TrimLeft(string(b), "-_")
	if len(name) > 63 {
		name = name[:63]
	}

	return name
}
