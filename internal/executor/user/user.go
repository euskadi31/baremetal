// Package user runs the official runner as a dedicated, unprivileged operating
// system account instead of the agent's own identity. It builds on the native
// executor (same process-tree supervision) and adds credential switching and
// ownership handling.
//
// This is a weak isolation boundary: it separates jobs from the agent's files
// and credentials through ordinary file permissions, but all runners on the
// node share the same account, and the kernel, network and processes are
// shared. It is NOT a sandbox; use the container executor for stronger
// separation. Baremetal never creates accounts and never runs jobs as root.
package user

import (
	"os/exec"
)

// identity is a resolved operating system account.
type identity struct {
	Name   string
	UID    uint32
	GID    uint32
	Groups []uint32
}

// Options configures the user executor.
type Options struct {
	// Account is the existing unprivileged account that runs jobs.
	Account string
	// WorkRoot is the agent's runner work directory (one subdirectory per instance).
	WorkRoot       string
	EnvPassthrough []string
	ExtraPath      []string
	// HostEnv is the environment to filter; defaults to os.Environ().
	HostEnv []string

	// Test seams; defaults are the real implementations.
	Geteuid    func() int
	Lookup     func(name string) (identity, error)
	Chown      func(path string, uid, gid int) error
	Credential func(cmd *exec.Cmd, id identity) error
	// Reachable reports the first directory from dir up to the root that id
	// cannot search (ok when there is none).
	Reachable func(dir string, id identity) (blocked string, ok bool)
}
