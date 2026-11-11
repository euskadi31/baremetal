//go:build !unix

package user

import (
	"context"
	"fmt"

	"github.com/euskadi31/baremetal/internal/executor"
)

// Executor is unavailable on this platform: the dedicated-user executor is
// implemented for Linux and macOS only in this version.
type Executor struct{}

// New returns an executor whose Check always reports ErrUnavailable.
func New(Options) *Executor { return &Executor{} }

// Name implements executor.Executor.
func (*Executor) Name() string { return "user" }

func errUnsupported() error {
	return fmt.Errorf("%w: user executor: not supported on this operating system in this version; use the native executor", executor.ErrUnavailable)
}

// Check implements executor.Executor.
func (*Executor) Check(context.Context) error { return errUnsupported() }

// Start implements executor.Executor.
func (*Executor) Start(context.Context, executor.Spec) (executor.Process, error) {
	return nil, errUnsupported()
}

// Cleanup implements executor.Executor; there is nothing to clean.
func (*Executor) Cleanup(context.Context, string) error { return nil }
