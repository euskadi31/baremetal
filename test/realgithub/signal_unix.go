//go:build realgithub && unix

package realgithub

import (
	"os/exec"
	"syscall"
)

func signalTerminate(cmd *exec.Cmd) error { return cmd.Process.Signal(syscall.SIGTERM) }
