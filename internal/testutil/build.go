// Package testutil holds helpers shared by tests only.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	buildOnce sync.Once
	buildDir  string
	buildErr  error
)

// FakeRunnerDir returns a directory laid out like an extracted runner
// (bin/Runner.Listener) containing the fakerunner test binary. The binary is
// built once per test process. Callers must treat the directory as read-only
// and copy it (runner.CloneTree) per instance.
func FakeRunnerDir(t testing.TB) string {
	t.Helper()

	buildOnce.Do(func() {
		buildDir, buildErr = os.MkdirTemp("", "baremetal-fakerunner-*")
		if buildErr != nil {
			return
		}

		name := "Runner.Listener"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}

		bin := filepath.Join(buildDir, "bin")
		if buildErr = os.MkdirAll(bin, 0o750); buildErr != nil {
			return
		}

		root, err := moduleRoot()
		if err != nil {
			buildErr = err

			return
		}

		cmd := exec.Command("go", "build", "-o", filepath.Join(bin, name), "./internal/testutil/fakerunner") //nolint:gosec // fixed args
		cmd.Dir = root

		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = &buildError{err: err, out: string(out)}
		}
	})

	if buildErr != nil {
		t.Fatalf("build fake runner: %v", buildErr)
	}

	return buildDir
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.out }

func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", os.ErrNotExist
		}

		dir = parent
	}
}
