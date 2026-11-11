package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/github"
)

func cfgFor(url, executor string, ack bool) *config.Config {
	c := &config.Config{GitHub: config.GitHubConfig{URL: url}, Pools: []config.Pool{{Name: "p", Executor: executor}}}
	c.Security.AllowNativeOnPublicRepo = ack

	return c
}

func vis(v github.Visibility, err error) VisibilityFunc {
	return func(context.Context) (github.Visibility, error) { return v, err }
}

func TestPublicRepoGuard(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	tests := []struct {
		name    string
		cfg     *config.Config
		vis     VisibilityFunc
		wantErr bool
	}{
		{"public + native, not acknowledged", cfgFor("https://github.com/o/r", "native", false), vis(github.VisibilityPublic, nil), true},
		{"public + user, not acknowledged", cfgFor("https://github.com/o/r", "user", false), vis(github.VisibilityPublic, nil), true},
		{"public + native, acknowledged", cfgFor("https://github.com/o/r", "native", true), vis(github.VisibilityPublic, nil), false},
		{"public + container is fine", cfgFor("https://github.com/o/r", "container", false), vis(github.VisibilityPublic, nil), false},
		{"private + native is fine", cfgFor("https://github.com/o/r", "native", false), vis(github.VisibilityPrivate, nil), false},
		{"unknown visibility only warns", cfgFor("https://github.com/o/r", "native", false), vis(github.VisibilityUnknown, errors.New("no token")), false},
		{"organization scope only warns", cfgFor("https://github.com/o", "native", false), vis(github.VisibilityPublic, nil), false},
		{"bad url", cfgFor("nonsense", "native", false), vis(github.VisibilityPublic, nil), true},
	}

	for _, tt := range tests {
		err := PublicRepoGuard(context.Background(), tt.cfg, tt.vis, log)
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", tt.name, err, tt.wantErr)
		}
	}

	err := PublicRepoGuard(context.Background(), cfgFor("https://github.com/o/r", "native", false), vis(github.VisibilityPublic, nil), log)
	if !errors.Is(err, ErrPublicRepoNotAcknowledged) {
		t.Fatalf("want ErrPublicRepoNotAcknowledged, got %v", err)
	}
}

func TestPATVisibilityRequiresPAT(t *testing.T) {
	t.Parallel()

	c := cfgFor("https://github.com/o/r", "native", false)
	c.GitHub.Auth.Type = "app"

	if _, err := PATVisibility(c)(context.Background()); err == nil {
		t.Fatal("app auth cannot check visibility")
	}

	c2 := cfgFor("https://github.com/o/r", "native", false)
	c2.GitHub.Auth.Type = "pat"
	c2.GitHub.Auth.TokenFile = "/nonexistent/token"

	if _, err := PATVisibility(c2)(context.Background()); err == nil {
		t.Fatal("missing token must be an error")
	}
}
