//go:build unix

package container

import (
	"os"
	"syscall"
)

// socketGID returns the owning group of the Docker socket so the (non-root)
// runner user can be added to it when the socket mount is explicitly enabled.
func socketGID(path string) (uint32, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}

	return st.Gid, true
}
