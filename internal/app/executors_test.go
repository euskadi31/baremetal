package app

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/executor"
)

func TestExecutorsRegistration(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}
	cfg.ApplyDefaults()

	exs := Executors(cfg)
	if exs[config.ExecNative] == nil {
		t.Fatal("native must always be registered")
	}

	if _, ok := exs[config.ExecUser]; ok {
		t.Fatal("user executor must not be registered without an account")
	}

	if _, ok := exs[config.ExecContainer]; ok != (runtime.GOOS == "linux") {
		t.Fatalf("container registered=%v on %s", ok, runtime.GOOS)
	}

	cfg.Executors.User.Account = "ci"
	exs = Executors(cfg)

	u, ok := exs[config.ExecUser]
	if runtime.GOOS == "windows" {
		if ok {
			t.Fatal("user executor must not be registered on windows")
		}

		return
	}

	if !ok || u.Name() != "user" {
		t.Fatalf("user executor missing: %v", ok)
	}

	// Without root the user executor must refuse with an actionable error,
	// never fall back to running as the agent.
	if os.Geteuid() != 0 {
		if err := u.Check(context.Background()); !errors.Is(err, executor.ErrUnavailable) {
			t.Fatalf("got %v", err)
		}
	}
}

func TestContainerExecutorUnavailableMessage(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "linux" {
		t.Skip("linux hosts may actually have a container engine")
	}

	cfg := &config.Config{Pools: []config.Pool{{Name: "p", OS: runtime.GOOS, Arch: runtime.GOARCH, Executor: config.ExecContainer}}}
	cfg.ApplyDefaults()

	err := checkExecutorsAvailable(context.Background(), cfg)
	if err == nil {
		t.Fatal("a container pool on a non-linux host must be refused, not silently run natively")
	}
}
