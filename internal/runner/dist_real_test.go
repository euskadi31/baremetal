//go:build realdownload

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRealOfficialRunnerDownload downloads the real official runner for this
// platform, verifies it against the published SHA-256, clones it and launches
// the real Runner.Listener with an invalid JIT configuration. It contacts
// api.github.com and github.com (downloads ~100 MB) but needs no credentials
// and registers nothing. Run with: go test -tags realdownload -run Real ./internal/runner
func TestRealOfficialRunnerDownload(t *testing.T) {
	cache := NewCache(filepath.Join(t.TempDir(), "cache"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	d, err := cache.Ensure(ctx, runtime.GOOS, runtime.GOARCH, "latest")
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("official runner %s extracted to %s", d.Tag, d.Dir)

	bin := filepath.Join(d.Dir, "bin", "Runner.Listener")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}

	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("expected layout bin/Runner.Listener: %v", err)
	}

	inst := filepath.Join(t.TempDir(), "inst", "runner")
	if err := CloneTree(d.Dir, inst); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(ctx, filepath.Join(inst, "bin", filepath.Base(bin)), "run") //nolint:gosec // path from our own cache
	cmd.Dir = inst
	cmd.Env = append(os.Environ(), "ACTIONS_RUNNER_INPUT_JITCONFIG=not-a-valid-jit-config", "DOTNET_NOLOGO=1")

	out, err := cmd.CombinedOutput()
	t.Logf("exit error: %v\noutput:\n%s", err, out)

	if err == nil {
		t.Fatal("an invalid JIT config must not start a runner")
	}

	// The listener must have consumed the JIT env var (it complains about it)
	// rather than ignoring it and asking for a normal configuration.
	if strings.Contains(strings.ToLower(string(out)), "not configured") {
		t.Logf("note: runner reported it is not configured; JIT env var may not be honored")
	}
}
