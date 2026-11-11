//go:build darwin

package resources

import "golang.org/x/sys/unix"

func totalMemory() (Bytes, error) {
	v, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, err
	}

	return Bytes(v), nil //nolint:gosec // physical memory fits in int64
}
