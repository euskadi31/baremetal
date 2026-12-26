//go:build unix

package native

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// treeControl supervises a runner's process tree. On Unix the runner leads a
// new process group and everything it spawns inherits that group, so one
// signal to the negative pgid reaches the whole tree. Descendants that call
// setsid/setpgid deliberately escape; that is a documented limitation of
// process-level supervision (use the container executor for stronger control).
type treeControl struct{ pgid int }

func newTree() *treeControl { return &treeControl{} }

func (t *treeControl) prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}

	cmd.SysProcAttr.Setpgid = true
}

func (t *treeControl) attach(cmd *exec.Cmd) error {
	t.pgid = cmd.Process.Pid

	return nil
}

func (t *treeControl) signal(sig syscall.Signal) error {
	if t.pgid <= 0 {
		return nil
	}

	err := syscall.Kill(-t.pgid, sig)
	// ESRCH: group already gone. EPERM: on macOS this is returned for a group
	// that only contains zombies; we created the group, so it is not a real
	// permission problem.
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}

	return err
}

func (t *treeControl) terminate() error { return t.signal(syscall.SIGTERM) }

func (t *treeControl) kill() error { return t.signal(syscall.SIGKILL) }

func (t *treeControl) close() {}

func signalName(ps *os.ProcessState) string {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return unix.SignalName(ws.Signal())
	}

	return ""
}

// stopStrays kills the processes that run a program from dir (see killStrays).
func stopStrays(dir string) error { return killStrays(dir, listExecutables, sigkill) }

// killOrphan kills a leftover runner process group if pid still looks like the
// recorded runner. The command-line check guards against PID reuse.
func killOrphan(pid int, runnerDir string) error {
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // numeric pid
	if err != nil {
		return nil //nolint:nilerr // process is gone
	}

	cmdline := string(out)
	if !strings.Contains(cmdline, "Runner.Listener") || (runnerDir != "" && !strings.Contains(cmdline, runnerDir)) {
		return nil // pid was reused by something else
	}

	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		// Fall back to the single process if it is not a group leader.
		if err2 := syscall.Kill(pid, syscall.SIGKILL); err2 != nil && !errors.Is(err2, syscall.ESRCH) {
			return err2
		}
	}

	return nil
}
