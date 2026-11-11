//go:build darwin

package runner

import (
	"errors"

	"golang.org/x/sys/unix"
)

func fastClone(src, dst string) (bool, error) {
	err := unix.Clonefile(src, dst, 0)
	if err == nil {
		return true, nil
	}

	// Not an APFS volume, or cross-device: fall back to a regular copy.
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOSYS) {
		return false, nil
	}

	return false, err
}
