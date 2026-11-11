package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/secrets"
)

// ErrPublicRepoNotAcknowledged is returned when a non-isolated executor would be
// attached to a public repository without explicit acknowledgment.
var ErrPublicRepoNotAcknowledged = errors.New("refusing to run workflows from a PUBLIC repository on a non-isolated executor")

// VisibilityFunc reports the visibility of the configured repository.
type VisibilityFunc func(ctx context.Context) (github.Visibility, error)

// usesSharedHostExecutor reports whether any pool runs jobs without a
// container boundary (native or dedicated-user processes on the host).
func usesSharedHostExecutor(cfg *config.Config) bool {
	for _, p := range cfg.Pools {
		if p.Executor == config.ExecNative || p.Executor == config.ExecUser {
			return true
		}
	}

	return false
}

// PublicRepoGuard enforces the native-executor policy for public repositories:
// anyone who can open a pull request could otherwise run code on this machine
// with access to everything the runner user can reach. It fails closed when the
// repository is public and security.allow_native_on_public_repo is not set. A
// visibility that cannot be determined (GitHub App auth, API error) yields a
// warning, not a failure, because blocking would break legitimate setups; the
// warning tells the operator what to verify.
func PublicRepoGuard(ctx context.Context, cfg *config.Config, vis VisibilityFunc, log *slog.Logger) error {
	target, err := config.ParseGitHubURL(cfg.GitHub.URL)
	if err != nil {
		return err
	}

	if target.Scope != config.ScopeRepository || !usesSharedHostExecutor(cfg) {
		if target.Scope == config.ScopeOrganization && usesSharedHostExecutor(cfg) {
			log.Warn("organization-scope runners on a non-isolated executor can be selected by any repository in the organization, including public ones; restrict the runner group's repository access", "org", target.Owner)
		}

		return nil
	}

	v, err := vis(ctx)

	switch {
	case err != nil:
		log.Warn("could not determine repository visibility; make sure this repository is private before using native or user executors", "repo", target.Slug(), "error", err)

		return nil
	case v == github.VisibilityPublic && !cfg.Security.AllowNativeOnPublicRepo:
		return fmt.Errorf("%w: %s is public. Pull requests from forks could execute arbitrary code on this machine. "+
			"Use the container executor, or make the repository private, or acknowledge the risk by setting "+
			"security.allow_native_on_public_repo: true after restricting fork pull request workflows (see docs/security)", ErrPublicRepoNotAcknowledged, target.Slug())
	case v == github.VisibilityPublic:
		log.Warn("native executor attached to a PUBLIC repository (explicitly acknowledged); restrict fork pull request workflows and never expose secrets or LAN access to this host", "repo", target.Slug())
	}

	return nil
}

// PATVisibility returns a VisibilityFunc backed by the GitHub REST API. For
// GitHub App authentication it returns an unknown-visibility error.
func PATVisibility(cfg *config.Config) VisibilityFunc {
	return func(ctx context.Context) (github.Visibility, error) {
		if cfg.GitHub.Auth.Type != "pat" {
			return github.VisibilityUnknown, errors.New("visibility check needs a personal access token")
		}

		target, err := config.ParseGitHubURL(cfg.GitHub.URL)
		if err != nil {
			return github.VisibilityUnknown, err
		}

		tok, err := secrets.Load(cfg.GitHub.Auth.TokenEnv, cfg.GitHub.Auth.TokenFile)
		if err != nil {
			return github.VisibilityUnknown, err
		}

		return github.RepoVisibility(ctx, &http.Client{Timeout: 15 * time.Second}, "", tok, target.Owner, target.Repo)
	}
}
