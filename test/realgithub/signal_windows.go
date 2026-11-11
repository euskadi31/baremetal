//go:build realgithub && windows

package realgithub

import "os/exec"

// Windows has no SIGTERM: killing the process is the best the harness can do.
func signalTerminate(cmd *exec.Cmd) error { return cmd.Process.Kill() }
