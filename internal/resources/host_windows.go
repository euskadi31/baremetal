//go:build windows

package resources

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func totalMemory() (Bytes, error) {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

	var m memoryStatusEx

	m.Length = uint32(unsafe.Sizeof(m))

	if r, _, err := proc.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, err
	}

	return Bytes(m.TotalPhys), nil //nolint:gosec // physical memory fits in int64
}

func diskUsage(path string) (free, size Bytes, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}

	var avail, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &totalFree); err != nil {
		return 0, 0, err
	}

	return Bytes(avail), Bytes(total), nil //nolint:gosec // bounded by device size
}
