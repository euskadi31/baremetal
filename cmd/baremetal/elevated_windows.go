//go:build windows

package main

import "golang.org/x/sys/windows"

// isElevated reports whether the process token is elevated (Administrator).
func isElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }
