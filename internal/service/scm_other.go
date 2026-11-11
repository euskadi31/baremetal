//go:build !windows

package service

import "context"

func scmInstall(context.Context, Spec) error       { return ErrUnsupported }
func scmDelete(context.Context, string) error      { return ErrUnsupported }
func scmControl(context.Context, string, Op) error { return ErrUnsupported }
func scmStatus(context.Context, string) (Status, error) {
	return Status{State: StateUnknown}, ErrUnsupported
}

// IsWindowsService reports whether the process was started by the Windows
// Service Control Manager. Always false off Windows.
func IsWindowsService() bool { return false }

// RunWindowsService is only available on Windows.
func RunWindowsService(string, func(context.Context) error) error { return ErrUnsupported }
