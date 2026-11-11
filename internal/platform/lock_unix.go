//go:build unix

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// FileLock is an exclusive advisory lock held for the life of the process.
type FileLock struct{ f *os.File }

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("another baremetal instance is already running with this data directory")

// Lock takes an exclusive non-blocking lock on path, creating it if needed.
func Lock(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // operator-chosen data dir
	if err != nil {
		return nil, err
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()

		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLocked
		}

		return nil, err
	}

	return &FileLock{f: f}, nil
}

// Unlock releases the lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}

	_ = unix.Flock(int(l.f.Fd()), unix.LOCK_UN) //nolint:gosec // fd fits int

	err := l.f.Close()
	l.f = nil

	return err
}
