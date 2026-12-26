//go:build linux

package native

import (
	"os"
	"strconv"
	"strings"
)

// listExecutables lists every process the agent may inspect with the path of
// its executable (/proc/<pid>/exe). Processes it may not inspect are skipped.
func listExecutables() ([]procExe, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}

	var procs []procExe

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		path, err := os.Readlink("/proc/" + e.Name() + "/exe")
		if err != nil {
			continue
		}

		procs = append(procs, procExe{pid: pid, path: strings.TrimSuffix(path, " (deleted)")})
	}

	return procs, nil
}
