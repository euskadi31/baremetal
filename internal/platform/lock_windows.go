//go:build windows

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// FileLock is an exclusive lock held for the life of the process.
type FileLock struct{ f *os.File }

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("another baremetal instance is already running with this data directory")

// Lock takes an exclusive non-blocking lock on path, creating it if needed.
func Lock(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // operator-chosen data dir
	if err != nil {
		return nil, err
	}

	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil { //nolint:gosec // handle conversion
		_ = f.Close()

		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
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

	ol := new(windows.Overlapped)
	_ = windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, ol) //nolint:gosec // handle conversion

	err := l.f.Close()
	l.f = nil

	return err
}
