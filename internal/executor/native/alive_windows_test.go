//go:build windows

package native

import "golang.org/x/sys/windows"

func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // test pid
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	ev, err := windows.WaitForSingleObject(h, 0)

	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}
