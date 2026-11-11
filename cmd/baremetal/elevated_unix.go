//go:build unix

package main

import "os"

// isElevated reports whether the process runs as root.
func isElevated() bool { return os.Geteuid() == 0 }
