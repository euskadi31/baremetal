// Package agent supervises runner instances on one machine. It receives
// lifecycle commands from the controller (in-process in standalone mode, over
// gRPC in distributed mode), provisions runners from the verified
// distribution cache, supervises the process tree, and cleans up. It never
// holds GitHub credentials: it only receives short-lived JIT configurations.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
)

// Dist provides verified runner distributions.
type Dist interface {
	Ensure(ctx context.Context, goos, goarch, tag string) (*runner.Distribution, error)
}

// Config configures an Agent.
type Config struct {
	NodeID string
	Name   string
	// WorkRoot holds one directory per runner instance; the agent only ever
	// deletes paths strictly inside it.
	WorkRoot string
	// DiagDir receives diagnostics for finished instances.
	DiagDir string
	Host    resources.Host
	Reserve resources.Reserve

	MaxRunners    int
	CPUOvercommit float64
	Labels        map[string]string

	Executors map[string]executor.Executor
	Dist      Dist
	Emit      fleet.Emitter

	StopGrace time.Duration
	// ReadyFallback emits Ready even if the "Listening for Jobs" marker was not
	// seen once the process has stayed alive this long. Zero disables it.
	ReadyFallback time.Duration
	// MinFreeDisk refuses to start a runner when free space on the work volume
	// would drop below this after the runner's own disk reservation.
	MinFreeDisk resources.Bytes

	CleanupBackoff backoff.Policy
	// Caches are shared cache directories kept under a size by deleting their
	// least recently used files, after jobs and every TrimInterval.
	Caches       []CacheLimit
	TrimInterval time.Duration
	trimGap      time.Duration // minimum time between two trims (tests shorten it)
	// DiskFree reports free bytes for the work volume; defaults to host detection.
	DiskFree func(path string) (resources.Bytes, error)
	Version  string
	Logger   *slog.Logger
}

// Agent implements fleet.Node.
type Agent struct {
	cfg  Config
	log  *slog.Logger
	info fleet.NodeInfo

	baseCtx context.Context //nolint:containedctx // lifetime context for background runner supervision
	wg      sync.WaitGroup

	mu      sync.Mutex
	runners map[string]*local

	trimKick chan struct{}      // nil without configured caches
	trimStop context.CancelFunc // interrupts an idle-time trim; guarded by mu
	// trimWarned remembers the build trees already reported, so each is
	// reported once rather than at every trim. Used by the trim loop only.
	trimWarned map[string]bool
}

type local struct {
	id      string
	phase   fleet.EventKind
	cancel  context.CancelFunc
	proc    executor.Process
	stopReq bool
	disk    resources.Bytes // disk reserved for this runner by the controller
}

// New creates an Agent. ctx bounds the lifetime of all background work; when
// it ends, supervision stops but runner processes are not killed (use
// Shutdown for that).
func New(ctx context.Context, cfg Config) (*Agent, error) {
	if cfg.WorkRoot == "" || cfg.NodeID == "" {
		return nil, errors.New("agent: NodeID and WorkRoot are required")
	}

	if cfg.Emit == nil {
		return nil, errors.New("agent: Emit is required")
	}

	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	if cfg.StopGrace == 0 {
		cfg.StopGrace = 30 * time.Second
	}

	if cfg.CleanupBackoff.Base == 0 {
		cfg.CleanupBackoff = backoff.Policy{Base: 2 * time.Second, Max: time.Minute, Factor: 2, Jitter: 0.2}
	}

	if cfg.DiskFree == nil {
		cfg.DiskFree = resources.DiskFree
	}

	if cfg.TrimInterval == 0 {
		cfg.TrimInterval = defaultTrimInterval
	}

	if cfg.trimGap == 0 {
		cfg.trimGap = defaultTrimGap
	}

	if err := os.MkdirAll(cfg.WorkRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create work root: %w", err)
	}

	a := &Agent{cfg: cfg, log: cfg.Logger.With("node", cfg.NodeID), baseCtx: ctx, runners: map[string]*local{}}

	names := make([]string, 0, len(cfg.Executors))

	for name, ex := range cfg.Executors {
		if err := ex.Check(ctx); err != nil {
			a.log.Warn("executor unavailable", "executor", name, "error", err)

			continue
		}

		names = append(names, name)
	}

	sort.Strings(names)

	a.info = fleet.NodeInfo{
		ID: cfg.NodeID, Name: cfg.Name, OS: cfg.Host.OS, Arch: cfg.Host.Arch, Executors: names, Labels: cfg.Labels,
		Capacity: cfg.Host.Offerable(cfg.Reserve), MaxRunners: cfg.MaxRunners, CPUOvercommit: cfg.CPUOvercommit, Version: cfg.Version,
	}

	if len(cfg.Caches) > 0 {
		a.trimKick = make(chan struct{}, 1)

		go a.trimLoop(ctx)
	}

	return a, nil
}

// SetEmit replaces the event sink, used when a node reconnects through a new
// link (the agent and its runners outlive the connection).
func (a *Agent) SetEmit(e fleet.Emitter) {
	a.mu.Lock()
	a.cfg.Emit = e
	a.mu.Unlock()
}

func (a *Agent) emitter() fleet.Emitter {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.cfg.Emit
}

// Info implements fleet.Node. Capacity reflects the disk free now, so a node
// reconnecting after its volume filled (or was cleaned) announces the truth.
func (a *Agent) Info() fleet.NodeInfo {
	info := a.info
	if r := a.Snapshot(); r.Capacity != nil {
		info.Capacity = *r.Capacity
	}

	return info
}

// Snapshot implements fleet.Node.
func (a *Agent) Snapshot() fleet.Report {
	a.mu.Lock()

	r := fleet.Report{}

	var held resources.Bytes

	for id, l := range a.runners {
		r.Runners = append(r.Runners, fleet.RunnerStatus{RunnerID: id, Phase: l.phase})
		held += l.disk
	}

	a.mu.Unlock()

	sort.Slice(r.Runners, func(i, j int) bool { return r.Runners[i].RunnerID < r.Runners[j].RunnerID })

	// Disk I/O stays outside the lock.
	if free, err := a.cfg.DiskFree(a.cfg.WorkRoot); err == nil {
		c := a.currentCapacity(free, held)
		r.Capacity = &c
	}

	return r
}

// currentCapacity is the capacity to offer given the volume's free space now.
// Runners of this node have already consumed part of free space for their
// own reservation, which the controller still counts as used: add their
// reservations back so they are not subtracted twice.
func (a *Agent) currentCapacity(free, held resources.Bytes) resources.Spec {
	c := a.info.Capacity
	c.Disk = max(free-a.cfg.Reserve.Disk+held, 0)

	return c
}

func (a *Agent) instanceDir(id string) string { return filepath.Join(a.cfg.WorkRoot, id) }

// Handle implements fleet.Node.
func (a *Agent) Handle(_ context.Context, cmd fleet.Command) error {
	switch {
	case cmd.Start != nil:
		return a.start(*cmd.Start)
	case cmd.Stop != nil:
		a.stop(cmd.Stop.RunnerID)

		return nil
	}

	return errors.New("empty command")
}

func (a *Agent) start(req fleet.StartRunner) error {
	if !executor.ValidID(req.RunnerID) {
		return fmt.Errorf("invalid runner id %q", req.RunnerID)
	}

	ex, ok := a.cfg.Executors[req.Executor]
	if !ok || !contains(a.info.Executors, req.Executor) {
		return fmt.Errorf("executor %q is not available on node %s", req.Executor, a.cfg.Name)
	}

	a.mu.Lock()
	if _, dup := a.runners[req.RunnerID]; dup {
		a.mu.Unlock()

		return nil // duplicate delivery: already running
	}

	ctx, cancel := context.WithCancel(a.baseCtx)
	l := &local{id: req.RunnerID, phase: fleet.EvPreparing, cancel: cancel, disk: req.Resources.Disk}
	a.runners[req.RunnerID] = l
	a.interruptTrimLocked()
	a.mu.Unlock()

	a.wg.Add(1)

	go func() {
		defer a.wg.Done()
		a.run(ctx, l, ex, req)
	}()

	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}

	return false
}

func (a *Agent) stop(id string) {
	a.mu.Lock()
	l, ok := a.runners[id]

	if ok {
		l.stopReq = true
	}

	a.mu.Unlock()

	if !ok {
		// Nothing here: confirm so the controller can finalize its record.
		a.emitter()(fleet.Event{RunnerID: id, Kind: fleet.EvCleaned})

		return
	}

	a.wg.Add(1)

	go func() {
		defer a.wg.Done()

		l.cancel() // aborts preparation if still in progress

		a.mu.Lock()
		proc := l.proc
		a.mu.Unlock()

		if proc != nil {
			// Use a context detached from baseCtx so stop completes during shutdown.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(a.baseCtx), a.cfg.StopGrace+30*time.Second)
			defer cancel()

			if err := proc.Stop(ctx, a.cfg.StopGrace); err != nil {
				a.log.Warn("stop runner", "runner", id, "error", err)
				_ = proc.Kill()
			}
		}
	}()
}

// startupRank orders the start-up phases. The runner's output is read
// concurrently with run(), so the ready marker can be seen before run()
// reports EvStarted; such a late, backward step is dropped.
var startupRank = map[fleet.EventKind]int{fleet.EvPreparing: 1, fleet.EvStarted: 2, fleet.EvReady: 3, fleet.EvRunning: 4}

func (a *Agent) emit(l *local, k fleet.EventKind, mod func(*fleet.Event)) {
	a.mu.Lock()
	cur, next := startupRank[l.phase], startupRank[k]
	backward := next > 0 && cur > next
	// Ready (or Running) seen before run() reported Started: report Started
	// first so the sequence stays complete; run()'s own Started is then a
	// backward step and dropped.
	missingStarted := next > startupRank[fleet.EvStarted] && cur < startupRank[fleet.EvStarted]

	if !backward && !missingStarted {
		l.phase = k
	}
	a.mu.Unlock()

	if backward {
		return
	}

	if missingStarted {
		a.emit(l, fleet.EvStarted, nil)
		a.emit(l, k, mod)

		return
	}

	e := fleet.Event{RunnerID: l.id, Kind: k}
	if mod != nil {
		mod(&e)
	}

	a.emitter()(e)
}

// run is the lifecycle of one runner on this node.
func (a *Agent) run(ctx context.Context, l *local, ex executor.Executor, req fleet.StartRunner) {
	log := a.log.With("runner", l.id, "pool", req.PoolID, "executor", req.Executor)
	dir := a.instanceDir(l.id)

	a.emit(l, fleet.EvPreparing, nil)

	proc, logFile, err := a.provision(ctx, l, ex, req, dir, log)
	if err != nil {
		log.Warn("provisioning failed", "error", err)

		// StartFailed first so the controller records the attempt outcome, then
		// the cleanup events that finalize the instance.
		a.emit(l, fleet.EvStartFailed, func(e *fleet.Event) { e.Error = err.Error() })

		if !a.cleanup(l, ex, dir, log) {
			a.retryCleanup(l, ex, dir, log)
		}

		a.forget(l)

		return
	}

	a.emit(l, fleet.EvStarted, nil)

	var fallback <-chan time.Time

	if a.cfg.ReadyFallback > 0 {
		t := time.NewTimer(a.cfg.ReadyFallback)
		defer t.Stop()

		fallback = t.C
	}

	for waiting := true; waiting; {
		select {
		case <-proc.Done():
			waiting = false
		case <-fallback:
			fallback = nil

			if a.phaseOf(l) == fleet.EvStarted {
				log.Info("ready marker not seen; assuming ready because the runner is alive")
				a.emit(l, fleet.EvReady, nil)
			}
		}
	}

	ex2 := proc.Exit()
	_ = logFile.Close()

	log.Info("runner exited", "code", ex2.Code, "signal", ex2.Signal, "forced", ex2.Forced)
	a.emit(l, fleet.EvExited, func(e *fleet.Event) {
		e.ExitCode, e.Forced = ex2.Code, ex2.Forced
		if ex2.Err != nil {
			e.Error = ex2.Err.Error()
		}
	})

	a.saveDiagnostics(l.id, dir, ex2)

	if !a.cleanup(l, ex, dir, log) {
		a.retryCleanup(l, ex, dir, log)
	}

	a.forget(l)
}

func (a *Agent) phaseOf(l *local) fleet.EventKind {
	a.mu.Lock()
	defer a.mu.Unlock()

	return l.phase
}

func (a *Agent) forget(l *local) {
	a.mu.Lock()
	delete(a.runners, l.id)
	a.mu.Unlock()

	a.kickTrim()
}

func (a *Agent) provision(ctx context.Context, l *local, ex executor.Executor, req fleet.StartRunner, dir string, log *slog.Logger) (executor.Process, io.Closer, error) {
	free, err := a.cfg.DiskFree(a.cfg.WorkRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("check disk space: %w", err)
	}

	if free < req.Resources.Disk+a.cfg.MinFreeDisk {
		return nil, nil, fmt.Errorf("insufficient disk space: %s free, runner needs %s (+%s reserve)", free.Human(), req.Resources.Disk.Human(), a.cfg.MinFreeDisk.Human())
	}

	dist, err := a.cfg.Dist.Ensure(ctx, a.cfg.Host.OS, a.cfg.Host.Arch, req.RunnerVersion)
	if err != nil {
		return nil, nil, fmt.Errorf("obtain runner distribution: %w", err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create instance dir: %w", err)
	}

	runnerDir := filepath.Join(dir, "runner")
	if err := runner.CloneTree(dist.Dir, runnerDir); err != nil {
		return nil, nil, fmt.Errorf("clone runner: %w", err)
	}

	logFile, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // inside instance dir
	if err != nil {
		return nil, nil, fmt.Errorf("open runner log: %w", err)
	}

	out := &outputWriter{
		dst: logFile, secrets: []string{req.JIT.Reveal()},
		onReady: func() { a.emit(l, fleet.EvReady, nil) },
		onJob:   func() { a.emit(l, fleet.EvRunning, nil) },
	}

	if err := ctx.Err(); err != nil {
		_ = logFile.Close()

		return nil, nil, err
	}

	proc, err := ex.Start(ctx, executor.Spec{
		InstanceID: l.id, RunnerDir: runnerDir, WorkDir: dir, JITConfig: req.JIT,
		CPUMilli: int64(req.Resources.CPU), Memory: int64(req.Resources.Memory), Image: req.Image, Output: out,
	})
	if err != nil {
		_ = logFile.Close()

		return nil, nil, err
	}

	a.mu.Lock()
	l.proc = proc
	stopped := l.stopReq
	a.mu.Unlock()

	if stopped { // a Stop raced with startup
		go func() { _ = proc.Stop(context.WithoutCancel(ctx), a.cfg.StopGrace) }()
	}

	log.Info("runner started", "pid", proc.PID())

	return proc, logFile, nil
}

// cleanup tears down everything the instance owns. It reports success; on
// failure it emits EvCleanupFail so the problem is visible, never silently
// succeeding.
func (a *Agent) cleanup(l *local, ex executor.Executor, dir string, log *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(a.baseCtx), 2*time.Minute)
	defer cancel()

	// Ensure no process (tree) is left, then drop executor-owned resources,
	// then the instance directory (which holds the runner clone, HOME, TMP,
	// workspace, credentials and the log).
	a.mu.Lock()
	proc := l.proc
	a.mu.Unlock()

	if proc != nil {
		_ = proc.Kill()
	}

	var errs []error

	if err := ex.Cleanup(ctx, l.id); err != nil {
		errs = append(errs, fmt.Errorf("executor cleanup: %w", err))
	}

	if err := removeInstanceDir(a.cfg.WorkRoot, dir); err != nil {
		errs = append(errs, fmt.Errorf("remove instance dir: %w", err))
	}

	if err := errors.Join(errs...); err != nil {
		log.Warn("cleanup failed", "error", err)
		a.emit(l, fleet.EvCleanupFail, func(e *fleet.Event) { e.Error = err.Error() })

		return false
	}

	a.emit(l, fleet.EvCleaned, nil)

	return true
}

// retryCleanup keeps retrying with backoff until cleanup succeeds or the agent
// shuts down.
func (a *Agent) retryCleanup(l *local, ex executor.Executor, dir string, log *slog.Logger) {
	for attempt := 0; ; attempt++ {
		t := time.NewTimer(a.cfg.CleanupBackoff.Delay(attempt))

		select {
		case <-a.baseCtx.Done():
			t.Stop()

			return
		case <-t.C:
		}

		if a.cleanup(l, ex, dir, log) {
			return
		}
	}
}

// saveDiagnostics preserves a bounded, redacted tail of the runner log and the
// exit outcome after the instance directory is deleted.
func (a *Agent) saveDiagnostics(id, dir string, ex executor.Exit) {
	if a.cfg.DiagDir == "" {
		return
	}

	if err := os.MkdirAll(a.cfg.DiagDir, 0o700); err != nil {
		return
	}

	tail := tailFile(filepath.Join(dir, "runner.log"), 64<<10)
	body := fmt.Sprintf("runner: %s\nexit_code: %d\nsignal: %s\nforced: %t\nfinished: %s\n--- last output ---\n%s",
		id, ex.Code, ex.Signal, ex.Forced, time.Now().UTC().Format(time.RFC3339), tail)

	_ = os.WriteFile(filepath.Join(a.cfg.DiagDir, id+".log"), []byte(body), 0o600)
}

// Recover removes instance directories (and orphaned runner processes) left by
// a previous agent run. Call it once at startup, before accepting commands.
// It returns the IDs it cleaned.
func (a *Agent) Recover(ctx context.Context) ([]string, error) {
	entries, err := os.ReadDir(a.cfg.WorkRoot)
	if err != nil {
		return nil, err
	}

	var cleaned []string

	var errs []error

	for _, e := range entries {
		id := e.Name()
		if !executor.ValidID(id) {
			continue // not ours; never touch unknown entries
		}

		a.mu.Lock()
		_, live := a.runners[id]
		a.mu.Unlock()

		if live {
			continue
		}

		for _, ex := range a.cfg.Executors {
			if err := ex.Cleanup(ctx, id); err != nil {
				errs = append(errs, err)
			}
		}

		if err := removeInstanceDir(a.cfg.WorkRoot, a.instanceDir(id)); err != nil {
			errs = append(errs, err)

			continue
		}

		cleaned = append(cleaned, id)
	}

	return cleaned, errors.Join(errs...)
}

// Shutdown stops every runner (graceful, then forced) and waits for cleanup.
// Used when the agent is told to stop and jobs should not outlive it.
func (a *Agent) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	ids := make([]string, 0, len(a.runners))

	for id := range a.runners {
		ids = append(ids, id)
	}
	a.mu.Unlock()

	for _, id := range ids {
		a.stop(id)
	}

	done := make(chan struct{})

	go func() { a.wg.Wait(); close(done) }()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait blocks until all background work has finished.
func (a *Agent) Wait() { a.wg.Wait() }

// ActiveCount returns the number of runners currently held.
func (a *Agent) ActiveCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return len(a.runners)
}
