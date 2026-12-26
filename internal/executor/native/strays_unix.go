//go:build unix

package native

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// procExe is a running process and the path of its executable.
type procExe struct {
	pid  int
	path string
}

// killStrays kills every process whose executable lies inside dir. A job can
// start processes that leave the runner's process group, so killing the group
// misses them: on macOS, XCTest launches the app under test through launchd
// (its parent is launchd, not the runner), and any job can call setsid. Such a
// process keeps running after the job, holds the runner directory open, and
// can disturb the next jobs (a second copy of the app under test). Nothing but
// the job runs a program from its runner directory, so that path identifies
// them. Processes of other users that cannot be signalled are skipped.
func killStrays(dir string, list func() ([]procExe, error), kill func(int) error) error {
	if dir == "" {
		return nil
	}

	roots := []string{filepath.Clean(dir)}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != roots[0] {
		roots = append(roots, real)
	}

	procs, err := list()
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}

	self := os.Getpid()

	var errs []error

	for _, p := range procs {
		if p.pid <= 1 || p.pid == self || !insideAny(p.path, roots) {
			continue
		}

		if err := kill(p.pid); err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
			errs = append(errs, fmt.Errorf("kill %d (%s): %w", p.pid, p.path, err))
		}
	}

	return errors.Join(errs...)
}

func insideAny(path string, roots []string) bool {
	for _, r := range roots {
		if path == r || strings.HasPrefix(path, r+string(filepath.Separator)) {
			return true
		}
	}

	return false
}

func sigkill(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }
