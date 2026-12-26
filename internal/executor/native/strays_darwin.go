//go:build darwin

package native

import (
	"bufio"
	"bytes"
	"os/exec"
	"strconv"
	"strings"
)

// listExecutables lists every process with the full path of its executable.
// On macOS `ps -o comm` prints that path (for an app launched by launchd too).
func listExecutables() ([]procExe, error) {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,comm=").Output()
	if err != nil {
		return nil, err
	}

	return parsePSExecutables(out), nil
}

func parsePSExecutables(out []byte) []procExe {
	var procs []procExe

	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())

		pidField, path, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}

		pid, err := strconv.Atoi(pidField)
		if err != nil {
			continue
		}

		procs = append(procs, procExe{pid: pid, path: strings.TrimSpace(path)})
	}

	return procs
}
