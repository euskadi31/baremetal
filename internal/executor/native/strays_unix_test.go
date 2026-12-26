//go:build unix

package native

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestKillStraysOnlyKillsProcessesFromTheDir(t *testing.T) {
	t.Parallel()

	// The instance directory is configured through a symlink, as a work root
	// may be: a process shows up under the configured path (its argv[0] on
	// macOS) or under the resolved one (/proc/<pid>/exe on Linux).
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(t.TempDir(), "link")

	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	procs := []procExe{
		{pid: 10, path: filepath.Join(real, "runner", "bin", "Runner.Worker")},
		{pid: 11, path: filepath.Join(link, "build", "App.app", "Contents", "MacOS", "App")}, // launched by launchd
		{pid: 12, path: real + "-other/bin/tool"},                                            // shares the prefix only
		{pid: 13, path: "/usr/libexec/testmanagerd"},
		{pid: 1, path: filepath.Join(link, "x")},
		{pid: os.Getpid(), path: filepath.Join(link, "agent")},
		{pid: 14, path: filepath.Join(real, "gone")},  // exited meanwhile
		{pid: 15, path: filepath.Join(real, "other")}, // another user's
	}

	var killed []int

	kill := func(pid int) error {
		killed = append(killed, pid)

		switch pid {
		case 14:
			return syscall.ESRCH
		case 15:
			return syscall.EPERM
		}

		return nil
	}

	if err := killStrays(link, func() ([]procExe, error) { return procs, nil }, kill); err != nil {
		t.Fatal(err)
	}

	slices.Sort(killed)

	if !slices.Equal(killed, []int{10, 11, 14, 15}) {
		t.Fatalf("killed %v, want the processes running from the directory only", killed)
	}

	// Any other failure is reported.
	err = killStrays(real, func() ([]procExe, error) { return procs[:1], nil }, func(int) error { return syscall.EINVAL })
	if err == nil || !strings.Contains(err.Error(), "Runner.Worker") {
		t.Fatalf("want the kill failure reported, got %v", err)
	}

	if err := killStrays(real, func() ([]procExe, error) { return nil, errors.New("boom") }, kill); err == nil {
		t.Fatal("a listing failure must be reported")
	}
}

// strayHelperEnv makes the test binary sleep instead of running tests, so a
// copy of it can stand for a program a job runs from its directory.
const strayHelperEnv = "BAREMETAL_STRAY_HELPER"

func TestStrayHelper(t *testing.T) {
	if os.Getenv(strayHelperEnv) != "1" {
		t.Skip("helper process")
	}

	time.Sleep(time.Minute)
}

// A process the job started in its own session (outside the runner's process
// group, as launchd does for an app under XCTest) is killed by Cleanup, while
// the same program run from outside the instance directory is left alone.
func TestCleanupKillsProcessesThatLeftTheRunnerGroup(t *testing.T) {
	t.Parallel()

	work := t.TempDir()
	e := New(Options{WorkRoot: work})
	id := "rstray"

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	inside := filepath.Join(work, id, "build", "helper")
	copyExecutable(t, self, inside)

	stray := startHelper(t, inside)
	outside := startHelper(t, self)

	if err := e.Cleanup(context.Background(), id); err != nil {
		t.Fatalf("cleanup: %v", err)
	}

	select {
	case <-stray:
	case <-time.After(10 * time.Second):
		t.Fatal("the process running from the instance directory survived Cleanup")
	}

	select {
	case <-outside:
		t.Fatal("a process running from outside the instance directory was killed")
	case <-time.After(300 * time.Millisecond):
	}
}

// startHelper starts path as a sleeping helper in a new session and returns a
// channel closed when it exits. The helper is killed when the test ends.
func startHelper(t *testing.T, path string) <-chan struct{} {
	t.Helper()

	var cmd *exec.Cmd

	// On Linux, executing a file just written fails with ETXTBSY while a
	// process forked meanwhile by a parallel test still holds the write
	// descriptor (until it execs). It clears within moments: retry.
	for attempt := 0; ; attempt++ {
		cmd = exec.Command(path, "-test.run=^TestStrayHelper$") //nolint:gosec // test binary
		cmd.Env = append(os.Environ(), strayHelperEnv+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

		err := cmd.Start()
		if err == nil {
			break
		}

		if !errors.Is(err, syscall.ETXTBSY) || attempt == 50 {
			t.Fatal(err)
		}

		time.Sleep(20 * time.Millisecond)
	}

	done := make(chan struct{})

	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})

	return done
}

func copyExecutable(t *testing.T, src, dst string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}

	in, err := os.Open(src) //nolint:gosec // the test binary
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}

	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}
