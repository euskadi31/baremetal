// Package native runs the official GitHub runner as a plain operating system
// process. It provides process-tree supervision and per-instance HOME/TMP
// directories, but it is NOT a security sandbox: jobs run with the privileges
// of the Baremetal agent's user and can reach everything that user can.
package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
)

// errNoGraceful is returned by treeControl.terminate when the platform has no
// graceful-stop mechanism for this process.
var errNoGraceful = errors.New("graceful stop not supported")

// startBusyRetries bounds the retries of a start refused with ETXTBSY
// (about 2s in total).
const startBusyRetries = 20

// Options configures the native executor.
type Options struct {
	// WorkRoot contains one directory per instance; used for orphan recovery.
	WorkRoot string
	// Home overrides HOME for runner processes. Empty = <instance>/home.
	Home string
	// EnvPassthrough names additional host variables to expose to jobs.
	EnvPassthrough []string
	// ExtraPath is prepended to PATH.
	ExtraPath []string
	// Caffeinate wraps the runner in `caffeinate -i` on macOS.
	Caffeinate bool
	// HostEnv is the environment to filter; defaults to os.Environ().
	HostEnv []string
	// Wrap lets the user executor adjust the command (credentials) before start.
	Wrap func(cmd *exec.Cmd) error
	// ExecName is the name reported by Name; defaults to "native".
	ExecName string
}

// Executor implements executor.Executor for native processes.
type Executor struct{ opts Options }

// New returns a native executor.
func New(opts Options) *Executor {
	if opts.ExecName == "" {
		opts.ExecName = "native"
	}

	return &Executor{opts: opts}
}

// Name implements executor.Executor.
func (e *Executor) Name() string { return e.opts.ExecName }

// Check implements executor.Executor. The native executor is always available
// on supported platforms.
func (e *Executor) Check(context.Context) error {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		return nil
	}

	return fmt.Errorf("%w: native executor does not support %s", executor.ErrUnavailable, runtime.GOOS)
}

// listenerPath returns the runner listener binary inside runnerDir.
func listenerPath(runnerDir string) string {
	name := "Runner.Listener"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	return filepath.Join(runnerDir, "bin", name)
}

// safeEnvKeys is the minimal set of host variables forwarded to runners.
var safeEnvKeys = []string{
	"PATH", "LANG", "LANGUAGE", "TZ", "TERM", "USER", "LOGNAME", "SHELL",
	// Windows basics needed to start processes.
	"SystemRoot", "SYSTEMROOT", "windir", "ComSpec", "COMSPEC", "PATHEXT", "ProgramFiles", "ProgramFiles(x86)", "ProgramData", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS",
}

// BuildEnv builds the runner environment: a filtered copy of the host
// environment (no Baremetal or GitHub credentials), per-instance HOME and
// temp directories, and the JIT configuration. Exposed for testing.
func (e *Executor) BuildEnv(spec executor.Spec) []string {
	host := e.opts.HostEnv
	if host == nil {
		host = os.Environ()
	}

	allowed := map[string]bool{}
	for _, k := range safeEnvKeys {
		allowed[strings.ToUpper(k)] = true
	}

	for _, k := range e.opts.EnvPassthrough {
		allowed[strings.ToUpper(k)] = true
	}

	env := map[string]string{}
	order := []string{}

	set := func(k, v string) {
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}

		env[k] = v
	}

	for _, kv := range host {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}

		if strings.HasPrefix(strings.ToUpper(k), "BAREMETAL_") || strings.HasPrefix(strings.ToUpper(k), "ACTIONS_RUNNER_INPUT_") {
			continue // never leak controller settings or a stale JIT config
		}

		if allowed[strings.ToUpper(k)] {
			set(k, v)
		}
	}

	if len(e.opts.ExtraPath) > 0 {
		sep := string(os.PathListSeparator)
		set("PATH", strings.Join(e.opts.ExtraPath, sep)+sep+env["PATH"])
	}

	home := e.opts.Home
	if home == "" {
		home = filepath.Join(spec.WorkDir, "home")
	}

	tmp := filepath.Join(spec.WorkDir, "tmp")

	set("HOME", home)
	set("TMPDIR", tmp)
	set("TEMP", tmp)
	set("TMP", tmp)

	if runtime.GOOS == "windows" {
		set("USERPROFILE", home)
		set("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		set("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	}

	set("DOTNET_NOLOGO", "1")
	set("DOTNET_CLI_TELEMETRY_OPTOUT", "1")
	set("ACTIONS_RUNNER_INPUT_JITCONFIG", spec.JITConfig.Reveal())

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+env[k])
	}

	return out
}

// Start implements executor.Executor.
func (e *Executor) Start(ctx context.Context, spec executor.Spec) (executor.Process, error) {
	if !executor.ValidID(spec.InstanceID) {
		return nil, fmt.Errorf("invalid instance id %q", spec.InstanceID)
	}

	bin := listenerPath(spec.RunnerDir)
	if _, err := os.Stat(bin); err != nil {
		return nil, fmt.Errorf("runner listener not found: %w", err)
	}

	home := e.opts.Home
	if home == "" {
		home = filepath.Join(spec.WorkDir, "home")
	}

	for _, d := range []string{home, filepath.Join(spec.WorkDir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("prepare %s: %w", d, err)
		}
	}

	args := []string{"run"}
	name := bin

	if e.opts.Caffeinate && runtime.GOOS == "darwin" {
		// -i prevents idle sleep only while the wrapped process lives.
		name, args = "caffeinate", append([]string{"-i", bin}, args...)
	}

	out := spec.Output
	if out == nil {
		out = io.Discard
	}

	var (
		cmd  *exec.Cmd
		tree *treeControl
	)

	for attempt := 0; ; attempt++ {
		// exec.Command (not CommandContext): the instance outlives the caller's
		// request context; lifetime is managed through Stop/Kill. A Cmd starts
		// only once, so every attempt builds a new one.
		cmd = exec.Command(name, args...) //nolint:gosec // argv array, no shell; bin is inside the instance dir
		cmd.Dir = spec.RunnerDir
		cmd.Env = e.BuildEnv(spec)
		cmd.Stdout, cmd.Stderr = out, out
		cmd.WaitDelay = 5 * time.Second // do not hang on inherited pipes

		tree = newTree()
		tree.prepare(cmd)

		if e.opts.Wrap != nil {
			if err := e.opts.Wrap(cmd); err != nil {
				tree.close()

				return nil, err
			}
		}

		if err := ctx.Err(); err != nil {
			tree.close()

			return nil, err
		}

		err := cmd.Start()
		if err == nil {
			break
		}

		tree.close()

		if !errors.Is(err, syscall.ETXTBSY) || attempt >= startBusyRetries {
			return nil, fmt.Errorf("start runner: %w", err)
		}

		// Linux refuses to execute a file that some process still has open for
		// writing. The runner binary was just copied into the instance, and any
		// process forked meanwhile (another runner starting) briefly inherits
		// the copy's descriptor until it execs: golang/go#22315. It clears in
		// milliseconds, so retry with a short, growing delay.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}

	if err := tree.attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()

		tree.close()

		return nil, fmt.Errorf("supervise runner: %w", err)
	}

	p := &process{cmd: cmd, tree: tree, done: make(chan struct{})}
	p.writePIDFile(spec.WorkDir)

	go p.wait()

	return p, nil
}

type pidFile struct {
	PID       int    `json:"pid"`
	RunnerDir string `json:"runner_dir"`
}

func (p *process) writePIDFile(workDir string) {
	data, err := json.Marshal(pidFile{PID: p.cmd.Process.Pid, RunnerDir: p.cmd.Dir})
	if err == nil {
		// Best effort: used only for orphan recovery after an agent crash.
		_ = os.WriteFile(filepath.Join(workDir, "runner.pid"), data, 0o600)
	}
}

type process struct {
	cmd  *exec.Cmd
	tree *treeControl

	done chan struct{}

	mu     sync.Mutex
	exit   executor.Exit
	forced bool
}

func (p *process) PID() int { return p.cmd.Process.Pid }

func (p *process) Done() <-chan struct{} { return p.done }

func (p *process) Exit() executor.Exit {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.exit
}

func (p *process) wait() {
	err := p.cmd.Wait()

	// The runner is gone; make sure nothing it spawned survives it.
	_ = p.tree.kill()
	p.tree.close()

	p.mu.Lock()
	p.exit = exitFrom(p.cmd, err, p.forced)
	p.mu.Unlock()

	close(p.done)
}

func exitFrom(cmd *exec.Cmd, err error, forced bool) executor.Exit {
	ex := executor.Exit{Forced: forced}
	if cmd.ProcessState != nil {
		ex.Code = cmd.ProcessState.ExitCode()
		ex.Signal = signalName(cmd.ProcessState)
	}

	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		ex.Err = err
	}

	return ex
}

func (p *process) Stop(ctx context.Context, grace time.Duration) error {
	select {
	case <-p.done:
		return nil
	default:
	}

	// When the platform cannot deliver a graceful signal (Windows services
	// have no console), skip straight to the forced path instead of idling.
	if err := p.tree.terminate(); !errors.Is(err, errNoGraceful) {
		t := time.NewTimer(grace)
		defer t.Stop()

		select {
		case <-p.done:
			return nil
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	p.markForced()

	if err := p.tree.kill(); err != nil {
		return err
	}

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *process) markForced() {
	p.mu.Lock()
	p.forced = true
	p.mu.Unlock()
}

func (p *process) Kill() error {
	p.markForced()

	return p.tree.kill()
}

// Cleanup implements executor.Executor. It kills a runner process left over
// from a previous agent run (identified by the instance pid file), then every
// process still running a program from the instance directory (one the job
// started outside the runner's process group), so the instance directory can
// be removed safely and nothing of the job outlives it.
func (e *Executor) Cleanup(_ context.Context, instanceID string) error {
	if !executor.ValidID(instanceID) || e.opts.WorkRoot == "" {
		return nil
	}

	dir := filepath.Join(e.opts.WorkRoot, instanceID)

	var errs []error

	if data, err := os.ReadFile(filepath.Join(dir, "runner.pid")); err == nil { //nolint:gosec // instanceID validated
		var pf pidFile
		if json.Unmarshal(data, &pf) == nil && pf.PID > 0 {
			errs = append(errs, killOrphan(pf.PID, pf.RunnerDir))
		}
	}

	errs = append(errs, stopStrays(dir))

	return errors.Join(errs...)
}
