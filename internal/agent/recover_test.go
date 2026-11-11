//go:build unix

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/testutil"
)

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)

	return err == nil || errors.Is(err, syscall.EPERM)
}

// A crashed agent leaves its runner processes (and their children) running.
// The next agent start must terminate them and wipe their directories so
// nothing keeps consuming resources or holding a JIT registration.
func TestRecoverKillsOrphanedRunnerProcessTree(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	childPID := filepath.Join(root, "child.pid")

	host := append(os.Environ(), "FAKE_RUNNER_MODE=children", "FAKE_RUNNER_PIDFILE="+childPID)
	exec1 := native.New(native.Options{WorkRoot: work, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE", "FAKE_RUNNER_PIDFILE"}})

	// "First agent": start a runner directly, then abandon it without cleanup.
	inst := filepath.Join(work, "rorphan")
	if err := runner.CloneTree(testutil.FakeRunnerDir(t), filepath.Join(inst, "runner")); err != nil {
		t.Fatal(err)
	}

	proc, err := exec1.Start(context.Background(), executor.Spec{
		InstanceID: "rorphan", RunnerDir: filepath.Join(inst, "runner"), WorkDir: inst, JITConfig: "x",
	})
	if err != nil {
		t.Fatal(err)
	}

	pid := proc.PID()

	var child int

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && child == 0 {
		if b, err := os.ReadFile(childPID); err == nil {
			child, _ = strconv.Atoi(string(b))
		}

		time.Sleep(20 * time.Millisecond)
	}

	if child == 0 || !alive(pid) || !alive(child) {
		t.Fatalf("setup failed: runner=%d child=%d", pid, child)
	}

	t.Cleanup(func() { _ = proc.Kill() })

	// "Restarted agent" on the same work root.
	a, err := New(context.Background(), Config{
		NodeID: "n1", WorkRoot: work, Emit: func(fleet.Event) {}, Executors: map[string]executor.Executor{"native": native.New(native.Options{WorkRoot: work})},
	})
	if err != nil {
		t.Fatal(err)
	}

	cleaned, err := a.Recover(context.Background())
	if err != nil || len(cleaned) != 1 || cleaned[0] != "rorphan" {
		t.Fatalf("recover: %v %v", cleaned, err)
	}

	// The runner leader and its child must both be gone, and the directory too.
	waitDead := func(p int) {
		t.Helper()

		for range 500 {
			select {
			case <-proc.Done():
			default:
			}

			if !alive(p) {
				return
			}

			time.Sleep(20 * time.Millisecond)
		}

		t.Fatalf("process %d survived Recover", p)
	}

	waitDead(pid)
	waitDead(child)

	if _, err := os.Stat(inst); !os.IsNotExist(err) {
		t.Fatal("orphan instance directory not removed")
	}
}
