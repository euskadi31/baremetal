package resources

import (
	"fmt"
	"runtime"
)

// Host describes the machine an agent runs on.
type Host struct {
	OS       string `json:"os"`   // GOOS value: linux, darwin, windows
	Arch     string `json:"arch"` // GOARCH value: amd64, arm64
	CPUs     int    `json:"cpus"`
	Memory   Bytes  `json:"memory"`
	DiskFree Bytes  `json:"disk_free"` // free space on the workspace volume
	DiskSize Bytes  `json:"disk_size"`
	Hostname string `json:"hostname,omitempty"`
}

// DetectHost inspects the local machine. workDir selects the volume whose
// free space is reported; it must exist.
func DetectHost(workDir string) (Host, error) {
	h := Host{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU()}

	mem, err := totalMemory()
	if err != nil {
		return h, fmt.Errorf("detect memory: %w", err)
	}

	h.Memory = mem

	free, size, err := diskUsage(workDir)
	if err != nil {
		return h, fmt.Errorf("detect disk space for %s: %w", workDir, err)
	}

	h.DiskFree, h.DiskSize = free, size

	return h, nil
}

// DiskFree reports the free space on the volume holding path.
func DiskFree(path string) (Bytes, error) {
	free, _, err := diskUsage(path)

	return free, err
}

// Reserve is the amount of host capacity withheld from runners.
type Reserve struct {
	CPU    MilliCPU `yaml:"cpu" json:"cpu"`
	Memory Bytes    `yaml:"memory" json:"memory"`
	Disk   Bytes    `yaml:"disk" json:"disk"`
}

// Offerable computes the capacity a node may offer to runners: host total
// (CPU, memory) and free disk, minus configured reserves, floored at zero.
func (h Host) Offerable(r Reserve) Spec {
	return Spec{
		CPU:    max(Cores(h.CPUs)-r.CPU, 0),
		Memory: max(h.Memory-r.Memory, 0),
		Disk:   max(h.DiskFree-r.Disk, 0),
	}
}
