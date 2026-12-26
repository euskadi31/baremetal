//go:build unix && !darwin && !linux

package native

// listExecutables is not implemented on this platform: stray processes are
// only stopped through the runner's process group.
func listExecutables() ([]procExe, error) { return nil, nil }
