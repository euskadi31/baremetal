//go:build unix

package main

import (
	"os"
	"syscall"
)

func sigterm() os.Signal { return syscall.SIGTERM }
