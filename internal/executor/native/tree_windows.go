//go:build windows

package native

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// treeControl supervises a runner's process tree with a Windows Job Object
// configured with KILL_ON_JOB_CLOSE: if the agent dies, Windows terminates
// every process in the job, so no orphaned runners survive an agent crash.
// There is a short window between process creation and job assignment during
// which a child could escape; the runner does not spawn workflow processes
// until a job is received, long after assignment.
type treeControl struct{ job windows.Handle }

func newTree() *treeControl { return &treeControl{} }

func (t *treeControl) prepare(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}

	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

func (t *treeControl) attach(cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
	}

	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)

		return fmt.Errorf("configure job object: %w", err)
	}

	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid)) //nolint:gosec // pid fits uint32
	if err != nil {
		_ = windows.CloseHandle(job)

		return fmt.Errorf("open runner process: %w", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)

		return fmt.Errorf("assign runner to job object: %w", err)
	}

	t.job = job

	return nil
}

// terminate reports errNoGraceful: a Windows service has no console on which to
// deliver CTRL_BREAK, so Stop goes directly to terminating the job object.
func (t *treeControl) terminate() error { return errNoGraceful }

func (t *treeControl) kill() error {
	if t.job == 0 {
		return nil
	}

	return windows.TerminateJobObject(t.job, 1)
}

func (t *treeControl) close() {
	// Closing the handle with KILL_ON_JOB_CLOSE also kills stragglers.
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}

func signalName(*os.ProcessState) string { return "" }

// stopStrays is a no-op on Windows: every process the runner starts belongs to
// its job object, which is terminated with it.
func stopStrays(string) error { return nil }

// killOrphan is a no-op on Windows: the job object already terminated the
// tree when the previous agent exited.
func killOrphan(int, string) error { return nil }
