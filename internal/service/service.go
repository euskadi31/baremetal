// Package service installs and controls Baremetal as an operating system
// service: systemd on Linux, launchd on macOS and the Service Control Manager
// on Windows.
//
// Every operation is expressed as a plan: an ordered list of Actions (write a
// file, run a command, call the SCM). Plans are pure functions of the Spec, so
// generated unit files and plists are unit-testable without privileges, and
// `--dry-run` can print exactly what would happen. Apply executes a plan and
// refuses, up front and with a precise message, when an action needs elevation
// the caller does not have; it never escalates privileges by itself.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// DefaultName is the service name used unless overridden.
const DefaultName = "baremetal"

// Errors.
var (
	// ErrNeedsElevation means an action requires root/administrator rights.
	ErrNeedsElevation = errors.New("elevated privileges required")
	// ErrUnsupported means the platform has no service backend.
	ErrUnsupported = errors.New("service management is not supported on this platform")
)

// Spec describes the service to install.
type Spec struct {
	Name        string
	DisplayName string
	Description string
	// Exec is the absolute path of the baremetal binary.
	Exec string
	Args []string
	// WorkDir is the service working directory (usually the data dir).
	WorkDir string
	// DataDir is owned by RunAs after install (system scopes only).
	DataDir string
	Env     map[string]string
	LogFile string
	// UserMode installs for the current user only: a systemd --user unit or a
	// macOS LaunchAgent (runs inside the login session, which Xcode, the
	// Simulator and the login keychain need).
	UserMode bool
	// RunAs is the unprivileged account jobs run as in system scopes. Baremetal
	// never runs jobs as root/administrator by default: for system scope it is
	// required on Linux (created when missing) and for macOS daemons.
	RunAs string
	// StopGrace is the runner stop grace period; service stop timeouts are
	// derived from it so jobs get time to wind down.
	StopGrace time.Duration
}

var nameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,63}$`)

// Normalize applies defaults and validates the spec.
func (s Spec) Normalize() (Spec, error) {
	if s.Name == "" {
		s.Name = DefaultName
	}

	if !nameRe.MatchString(s.Name) {
		return s, fmt.Errorf("invalid service name %q", s.Name)
	}

	if s.DisplayName == "" {
		s.DisplayName = "Baremetal GitHub Actions runner autoscaler"
	}

	if s.Description == "" {
		s.Description = "Autoscales ephemeral GitHub Actions runners on this machine (https://baremetal.tools)"
	}

	if s.StopGrace <= 0 {
		s.StopGrace = 30 * time.Second
	}

	return s, nil
}

// Op is a service operation.
type Op string

// Operations.
const (
	OpInstall   Op = "install"
	OpUninstall Op = "uninstall"
	OpStart     Op = "start"
	OpStop      Op = "stop"
	OpRestart   Op = "restart"
)

// State of a service.
type State string

// States.
const (
	StateNotInstalled State = "not-installed"
	StateStopped      State = "stopped"
	StateRunning      State = "running"
	StateFailed       State = "failed"
	StateUnknown      State = "unknown"
)

// Status is a service status snapshot.
type Status struct {
	State     State
	Installed bool
	Enabled   bool
	PID       int
	Detail    string
}

// ActionKind classifies an Action.
type ActionKind string

// Action kinds.
const (
	KindWriteFile ActionKind = "write-file"
	KindRemove    ActionKind = "remove-file"
	KindMkdir     ActionKind = "mkdir"
	KindExec      ActionKind = "exec"
	KindFunc      ActionKind = "call"
	// KindWait repeats Argv until it fails, for at most Timeout: it waits for
	// something to be gone, such as a service launchd is still unloading.
	KindWait ActionKind = "wait"
)

// waitPoll is how often a KindWait action repeats its probe.
const waitPoll = 200 * time.Millisecond

// Action is one step of a plan.
type Action struct {
	Kind    ActionKind
	Desc    string
	Path    string
	Content string
	Mode    os.FileMode
	Argv    []string
	// If/Unless run a probe command first; the action runs only when the probe
	// exits 0 (If) or non-zero (Unless).
	If     []string
	Unless []string
	// Once names the If/Unless probe's answer for the whole plan: the first
	// action with this name runs the probe, later ones reuse its answer. A
	// reload needs it: "load again" must know whether the service was loaded
	// before "unload" ran, not after.
	Once string
	// Timeout bounds a KindWait action.
	Timeout time.Duration
	// IgnoreError makes failure non-fatal (e.g. stopping a service that is not running).
	IgnoreError bool
	// Elevation, when set, is the message explaining why root/administrator
	// rights are needed.
	Elevation string
	// Fn implements KindFunc actions (Windows SCM calls).
	Fn func(ctx context.Context) error
}

// Runner executes commands. Tests inject a fake; production uses execRunner.
type Runner interface {
	Run(ctx context.Context, argv []string) ([]byte, error)
}

type execRunner struct{}

// ExecRunner returns a Runner that executes argv directly (no shell).
func ExecRunner() Runner { return execRunner{} }

func (execRunner) Run(ctx context.Context, argv []string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // argv array, no shell; commands are fixed by this package

	return cmd.CombinedOutput()
}

// Manager builds plans and reads status for one backend.
type Manager interface {
	// Kind names the backend ("systemd", "launchd", "windows-scm").
	Kind() string
	Plan(op Op, spec Spec) ([]Action, error)
	Status(ctx context.Context, r Runner, spec Spec) (Status, error)
}

// ApplyOptions controls Apply.
type ApplyOptions struct {
	Runner Runner
	// Elevated reports whether the process has root/administrator rights.
	Elevated bool
	// DryRun prints the plan to Out instead of executing it.
	DryRun bool
	Out    io.Writer
}

// Describe renders an action for dry-run output and logs.
func (a Action) Describe() string {
	var b strings.Builder

	cond := ""

	when := ""
	if a.Once != "" {
		when = " at the start"
	}

	switch {
	case len(a.If) > 0:
		cond = " (only if `" + strings.Join(a.If, " ") + "` succeeds" + when + ")"
	case len(a.Unless) > 0:
		cond = " (unless `" + strings.Join(a.Unless, " ") + "` succeeds" + when + ")"
	}

	switch a.Kind {
	case KindWriteFile:
		fmt.Fprintf(&b, "write %s (mode %04o)%s\n", a.Path, a.Mode.Perm(), cond)

		for _, l := range strings.Split(strings.TrimRight(a.Content, "\n"), "\n") {
			b.WriteString("    | " + l + "\n")
		}
	case KindMkdir:
		fmt.Fprintf(&b, "create directory %s (mode %04o)%s\n", a.Path, a.Mode.Perm(), cond)
	case KindRemove:
		fmt.Fprintf(&b, "remove %s%s\n", a.Path, cond)
	case KindExec:
		fmt.Fprintf(&b, "run: %s%s\n", strings.Join(a.Argv, " "), cond)
	case KindWait:
		fmt.Fprintf(&b, "%s: wait until `%s` fails (at most %s)%s\n", a.Desc, strings.Join(a.Argv, " "), a.Timeout, cond)
	default:
		fmt.Fprintf(&b, "%s%s\n", a.Desc, cond)
	}

	if a.Elevation != "" {
		fmt.Fprintf(&b, "    (requires elevation: %s)\n", a.Elevation)
	}

	return b.String()
}

// Apply executes (or, with DryRun, prints) a plan. Elevation is checked for the
// whole plan before anything runs so a half-applied install cannot happen.
func Apply(ctx context.Context, actions []Action, o ApplyOptions) error {
	if o.DryRun {
		for _, a := range actions {
			fmt.Fprint(o.Out, a.Describe())
		}

		return nil
	}

	if !o.Elevated {
		for _, a := range actions {
			if a.Elevation != "" {
				return fmt.Errorf("%w: %s", ErrNeedsElevation, a.Elevation)
			}
		}
	}

	r := o.Runner
	if r == nil {
		r = ExecRunner()
	}

	once := map[string]bool{}

	for _, a := range actions {
		if skip, err := shouldSkip(ctx, r, a, once); err != nil {
			return err
		} else if skip {
			continue
		}

		err := applyOne(ctx, r, a)
		if err != nil && !a.IgnoreError {
			return fmt.Errorf("%s: %w", strings.TrimSpace(firstLine(a.Describe())), err)
		}
	}

	return nil
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")

	return l
}

func shouldSkip(ctx context.Context, r Runner, a Action, once map[string]bool) (bool, error) {
	probe := a.If
	if len(probe) == 0 {
		probe = a.Unless
	}

	if len(probe) == 0 {
		return false, nil
	}

	ok, seen := once[a.Once]
	if a.Once == "" || !seen {
		_, err := r.Run(ctx, probe)
		ok = err == nil

		if a.Once != "" {
			once[a.Once] = ok
		}
	}

	if len(a.If) > 0 {
		return !ok, nil
	}

	return ok, nil
}

// waitUntilFails repeats argv until it fails or timeout passes.
func waitUntilFails(ctx context.Context, r Runner, argv []string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tick := time.NewTicker(waitPoll)
	defer tick.Stop()

	for {
		if _, err := r.Run(ctx, argv); err != nil && ctx.Err() == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("`%s` still succeeds after %s", strings.Join(argv, " "), timeout)
		case <-tick.C:
		}
	}
}

func applyOne(ctx context.Context, r Runner, a Action) error {
	switch a.Kind {
	case KindMkdir:
		return os.MkdirAll(a.Path, a.Mode.Perm())
	case KindWriteFile:
		if err := os.MkdirAll(filepath.Dir(a.Path), 0o755); err != nil { //nolint:gosec // service definition directories are world-readable by convention
			return err
		}

		return writeAtomic(a.Path, []byte(a.Content), a.Mode)
	case KindRemove:
		if err := os.Remove(a.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	case KindExec:
		out, err := r.Run(ctx, a.Argv)
		if err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}

		return nil
	case KindFunc:
		return a.Fn(ctx)
	case KindWait:
		return waitUntilFails(ctx, r, a.Argv, a.Timeout)
	}

	return fmt.Errorf("unknown action kind %q", a.Kind)
}

// writeAtomic writes via a temp file + rename so a crash never leaves a
// truncated service definition.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".baremetal-*")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name()) //nolint:errcheck // best-effort cleanup

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Chmod(tmp.Name(), mode.Perm()); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// Options configure manager construction.
type Options struct {
	// Home is the user's home directory (for user-scope paths).
	Home string
	// UID is the numeric user ID (launchd gui/<uid> domain).
	UID int
	// Username is the current user, for `loginctl enable-linger`.
	Username string
}

// New returns the Manager for goos.
func New(goos string, o Options) (Manager, error) {
	switch goos {
	case "linux":
		return &systemd{o: o}, nil
	case "darwin":
		return &launchd{o: o}, nil
	case "windows":
		return &windowsSCM{}, nil
	}

	return nil, fmt.Errorf("%w: %s", ErrUnsupported, goos)
}

// DefaultUserMode picks the default scope: user scope unless the caller has
// root on Linux, and always user scope (LaunchAgent) on macOS. Windows services
// are always machine-wide.
func DefaultUserMode(goos string, elevated bool) bool {
	switch goos {
	case "linux":
		return !elevated
	case "darwin":
		return true
	}

	return false
}
