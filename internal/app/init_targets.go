package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/secrets"
)

// findTarget returns the configured target for t, if cfg already serves it.
func findTarget(cfg *config.Config, t config.Target) (config.TargetConfig, bool) {
	for _, ct := range cfg.EffectiveTargets() {
		if pt, err := config.ParseGitHubURL(ct.URL); err == nil && strings.EqualFold(pt.URL, t.URL) {
			return ct, true
		}
	}

	return config.TargetConfig{}, false
}

// configuredURLs lists the GitHub URLs cfg serves.
func configuredURLs(cfg *config.Config) string {
	var out []string
	for _, t := range cfg.EffectiveTargets() {
		out = append(out, t.URL)
	}

	return strings.Join(out, ", ")
}

// uniqueTargetName returns base, or base with a numeric suffix, so that it is
// not already used by a target of cfg.
func uniqueTargetName(cfg *config.Config, base string) string {
	if base == "" {
		base = "target"
	}

	taken := map[string]bool{}
	for _, t := range cfg.Targets {
		taken[t.Name] = true
	}

	name := base
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}

	return name
}

// addTarget extends an existing configuration so that it also serves target,
// with the same pools and machines (and their shared capacity). A
// single-target configuration is first converted to the targets list. It
// verifies credentials, registers the scale sets on the new target, writes the
// configuration (keeping a .bak) and restarts the service.
func (d *InitDeps) addTarget(ctx context.Context, o InitOptions, _ *config.Config, target config.Target, cfgPath string, res *InitResult) (*InitResult, error) {
	// Re-read the file without BAREMETAL_* environment overrides: they must
	// not be frozen into the rewritten configuration.
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // operator-chosen config path
	if err != nil {
		return nil, err
	}

	cfg, err := config.Parse(raw)
	if err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("existing configuration is invalid: %w (fix it before adding a target)", err)
	}

	if !cfg.MultiTarget() {
		first := config.TargetConfig{Name: config.DeriveTargetName(cfg.GitHub.URL), URL: cfg.GitHub.URL, RunnerGroup: cfg.GitHub.RunnerGroup, Auth: cfg.GitHub.Auth}
		cfg.Targets = []config.TargetConfig{first}
		cfg.GitHub.URL = ""

		d.printf("Converting %s to the multi-target form: %s becomes target %q, and its pools are now identified as %q/<pool>.\n",
			cfgPath, first.URL, first.Name, first.Name)
	}

	name := uniqueTargetName(cfg, config.DeriveTargetName(target.URL))

	d.printf("Adding %s as target %q. Every pool serves it too, sharing the same machines.\n", target.URL, name)

	cr, err := d.addCredentials(ctx, o, cfg, target, name)
	if err != nil {
		return nil, err
	}

	cfg.Targets = append(cfg.Targets, config.TargetConfig{Name: name, URL: target.URL, Auth: cr.auth})
	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	t := cfg.Targets[len(cfg.Targets)-1]
	tcfg := cfg.ForTarget(t)
	res.Config = cfg

	var gh InitGitHub

	if d.NewGitHub != nil {
		if gh, err = d.NewGitHub(tcfg, cr.token); err != nil {
			return nil, fmt.Errorf("create GitHub client: %w", err)
		}

		d.printf("Verifying GitHub credentials and permissions for %s...\n", target.Slug())

		if err := gh.Check(ctx, poolNames(tcfg)); err != nil {
			if !errors.Is(err, github.ErrAuth) {
				return nil, fmt.Errorf("verify GitHub access: %w", err)
			}

			hint := ""
			if cr.source == "default token" {
				hint = "\nThe default token cannot manage runners there. Fine-grained tokens are limited to one organization: " +
					"pass --token-file with a token for " + target.Owner + " (it is stored separately)."
			}

			return nil, fmt.Errorf("%w%s\n\nGitHub rejected the credentials or they lack permission.\n%s", err, hint, PermissionGuidance(target))
		}
	}

	if err := d.publicRepoGate(ctx, o, tcfg, target, cr.token); err != nil {
		return nil, err
	}

	cfg.Security.AllowNativeOnPublicRepo = cfg.Security.AllowNativeOnPublicRepo || tcfg.Security.AllowNativeOnPublicRepo

	if gh != nil {
		for _, p := range tcfg.Pools {
			ss, err := gh.EnsureScaleSet(ctx, p.Name, p.Labels)
			if err != nil {
				return nil, fmt.Errorf("register scale set %q on %s: %w", p.Name, target.Slug(), err)
			}

			d.printf("Scale set %q ready on %s (id %d).\n", ss.Name, target.Slug(), ss.ID)
		}
	}

	if cr.saveToken {
		if err := secrets.Save(t.Auth.TokenFile, cr.token); err != nil {
			return nil, fmt.Errorf("store token: %w", err)
		}

		res.TokenSaved = true

		d.printf("Token for %s stored in %s (permissions 0600).\n", target.Slug(), t.Auth.TokenFile)
	}

	if err := writeConfig(cfgPath, cfg, true); err != nil {
		return nil, err
	}

	res.ConfigWritten = true

	d.printf("Configuration written to %s (previous version kept as %s.bak)\n", cfgPath, cfgPath)

	for _, p := range tcfg.Pools {
		res.RunsOn = append(res.RunsOn, p.Labels[0])
	}

	if err := d.finishService(ctx, o, cfg, cfgPath, res); err != nil {
		return nil, err
	}

	d.printSummary(res)

	return res, nil
}

// addCredentials picks credentials for an additional target. Explicit flags
// win; otherwise the default token (github.auth) is tried, which works for a
// classic token that administers several organizations. A GitHub App
// installation belongs to one organization, so it is never reused implicitly.
// Anything that has to be stored goes to the target's own token file.
func (d *InitDeps) addCredentials(ctx context.Context, o InitOptions, cfg *config.Config, t config.Target, name string) (creds, error) {
	explicit := o.TokenFile != "" || o.TokenEnv != "" || o.AppClientID != "" || o.AppInstallationID != 0 || o.AppPrivateKeyFile != ""

	if !explicit {
		a := cfg.GitHub.Auth

		switch a.Type {
		case "app":
			d.printf("Note: the default credentials are a GitHub App installation, which is specific to one organization. "+
				"For %s pass --app-client-id, --app-installation-id and --app-private-key-file (or a token).\n", t.Owner)
		default:
			if v, err := secrets.Load(a.TokenEnv, a.TokenFile); err == nil {
				d.printf("Using the default token (%s) for %s.\n", a.TokenFile, t.Slug())

				// An empty auth block inherits github.auth.
				return creds{token: v, source: "default token"}, nil
			}
		}
	}

	return resolveCredentials(ctx, d, o, nil, false, t, config.TargetTokenFile(cfg.DataDir, name))
}
