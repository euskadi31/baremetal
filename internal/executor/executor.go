// Package executor defines how a runner instance is launched and supervised.
// Implementations live in subpackages (native, user, container). The
// interface is intentionally small: add methods only when a real executor
// needs them. Future isolation levels (sandbox, microvm, vm) would be new
// implementations of this same interface.
package executor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"
)

// ErrUnavailable is returned by Check when an executor cannot run on this host.
var ErrUnavailable = errors.New("executor unavailable")

// Secret holds a sensitive string that never prints itself.
type Secret string

// String redacts the value.
func (Secret) String() string { return "[REDACTED]" }

// GoString redacts the value for %#v.
func (Secret) GoString() string { return "[REDACTED]" }

// LogValue redacts the value for slog.
func (Secret) LogValue() slog.Value { return slog.StringValue("[REDACTED]") }

// Reveal returns the underlying value. Call sites should be few and obvious.
func (s Secret) Reveal() string { return string(s) }

// Spec describes one runner instance to start.
type Spec struct {
	// InstanceID is Baremetal's unique runner instance ID.
	InstanceID string
	// RunnerDir is this instance's private copy of the runner distribution.
	RunnerDir string
	// WorkDir is the instance-owned directory for HOME, TMP and job workspaces.
	// Cleanup deletes it entirely.
	WorkDir string
	// JITConfig is the encoded just-in-time runner configuration.
	JITConfig Secret
	// CPU/Memory limits are enforced only by executors that can (container).
	CPUMilli int64
	Memory   int64
	// Image is the OCI image (container executor only).
	Image string
	// Output receives combined stdout/stderr of the runner.
	Output io.Writer
}

// Exit describes how a process ended.
type Exit struct {
	Code   int
	Signal string
	// Forced is true when Baremetal had to kill the process.
	Forced bool
	Err    error
}

// Process is a running runner instance.
type Process interface {
	// PID returns the OS process ID (0 if not applicable).
	PID() int
	// Done is closed once the process and its descendants are gone.
	Done() <-chan struct{}
	// Exit returns how the process ended; valid after Done is closed.
	Exit() Exit
	// Stop requests graceful termination and force-kills the whole process
	// tree after grace. It returns once the process is gone or ctx ends.
	Stop(ctx context.Context, grace time.Duration) error
	// Kill terminates the entire process tree immediately.
	Kill() error
}

// Executor launches runner instances.
type Executor interface {
	// Name is the configuration name ("native", "user", "container").
	Name() string
	// Check reports nil when this executor is usable on the host, or an error
	// wrapping ErrUnavailable explaining what is missing.
	Check(ctx context.Context) error
	// Start launches the runner described by spec.
	Start(ctx context.Context, spec Spec) (Process, error)
	// Cleanup releases anything the executor created outside spec.WorkDir for
	// an instance (for example a container). It must be idempotent and safe to
	// call for instances that never started.
	Cleanup(ctx context.Context, instanceID string) error
}
