package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/testutil"
)

type fakeDist struct {
	dir string
	err error
}

func (f fakeDist) Ensure(context.Context, string, string, string) (*runner.Distribution, error) {
	if f.err != nil {
		return nil, f.err
	}

	return &runner.Distribution{Tag: "v0.0.0", Dir: f.dir}, nil
}

type collector struct {
	mu     sync.Mutex
	events []fleet.Event
	cond   *sync.Cond
}

func newCollector() *collector {
	c := &collector{}
	c.cond = sync.NewCond(&c.mu)

	return c
}

func (c *collector) emit(e fleet.Event) {
	c.mu.Lock()
	c.events = append(c.events, e)
	c.mu.Unlock()
	c.cond.Broadcast()
}

// wait blocks until runner id has produced an event of the given kind.
func (c *collector) wait(t *testing.T, id string, kind fleet.EventKind) fleet.Event {
	t.Helper()

	done := make(chan fleet.Event, 1)

	go func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		for {
			for _, e := range c.events {
				if e.RunnerID == id && e.Kind == kind {
					done <- e

					return
				}
			}

			c.cond.Wait()
		}
	}()

	select {
	case e := <-done:
		return e
	case <-time.After(30 * time.Second):
		c.mu.Lock()
		defer c.mu.Unlock()
		t.Fatalf("timed out waiting for %s/%s; events: %+v", id, kind, c.events)
	}

	return fleet.Event{}
}

func (c *collector) kinds(id string) []fleet.EventKind {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out []fleet.EventKind

	for _, e := range c.events {
		if e.RunnerID == id {
			out = append(out, e.Kind)
		}
	}

	return out
}

type harness struct {
	a    *Agent
	col  *collector
	root string
	diag string
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()

	root := t.TempDir()
	col := newCollector()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := Config{
		NodeID: "n1", Name: "node-1", WorkRoot: filepath.Join(root, "work"), DiagDir: filepath.Join(root, "diag"),
		Host:      resources.Host{OS: "linux", Arch: "amd64", CPUs: 8, Memory: 16 * resources.GiB, DiskFree: 100 * resources.GiB},
		Reserve:   resources.Reserve{CPU: 1000, Memory: resources.GiB, Disk: resources.GiB},
		Executors: map[string]executor.Executor{},
		Dist:      fakeDist{dir: testutil.FakeRunnerDir(t)},
		Emit:      col.emit, StopGrace: 2 * time.Second,
		DiskFree:       func(string) (resources.Bytes, error) { return 100 * resources.GiB, nil },
		CleanupBackoff: backoff.Policy{Base: time.Millisecond, Max: 5 * time.Millisecond, Factor: 2},
	}

	host := append(os.Environ(), "FAKE_RUNNER_MODE=job", "FAKE_RUNNER_DELAY=0s")
	cfg.Executors["native"] = native.New(native.Options{
		WorkRoot: cfg.WorkRoot, HostEnv: host,
		EnvPassthrough: []string{"FAKE_RUNNER_MODE", "FAKE_RUNNER_DELAY", "FAKE_RUNNER_JOB_START"},
	})

	if mutate != nil {
		mutate(&cfg)
	}

	a, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Stop the runners and wait for them before the temporary directory is
	// removed: a runner process that is still alive keeps its directory in
	// use, and Windows refuses to delete it ("The directory is not empty").
	// Cleanups run last in, first out, so this one runs before TempDir's.
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer scancel()

		if err := a.Shutdown(sctx); err != nil {
			t.Errorf("agent shutdown: %v", err)
		}
	})

	return &harness{a: a, col: col, root: cfg.WorkRoot, diag: cfg.DiagDir}
}

func start(id string) fleet.Command {
	return fleet.Command{Start: &fleet.StartRunner{
		RunnerID: id, PoolID: "p", RunnerName: "bm-" + id, Executor: "native", JIT: "TOPSECRETJIT",
		Resources: resources.Spec{CPU: 1000, Memory: resources.GiB, Disk: resources.GiB},
	}}
}

func TestInfo(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	info := h.a.Info()

	if info.ID != "n1" || len(info.Executors) != 1 || info.Executors[0] != "native" {
		t.Fatalf("%+v", info)
	}

	want := resources.Spec{CPU: resources.Cores(7), Memory: 15 * resources.GiB, Disk: 99 * resources.GiB}
	if info.Capacity != want {
		t.Fatalf("capacity %+v want %+v", info.Capacity, want)
	}
}

func TestRunnerFullLifecycle(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	if err := h.a.Handle(context.Background(), start("r1")); err != nil {
		t.Fatal(err)
	}

	h.col.wait(t, "r1", fleet.EvCleaned)

	got := h.col.kinds("r1")
	want := []fleet.EventKind{fleet.EvPreparing, fleet.EvStarted, fleet.EvReady, fleet.EvRunning, fleet.EvExited, fleet.EvCleaned}

	if !subsequence(got, want) {
		t.Fatalf("events %v do not contain lifecycle %v in order", got, want)
	}

	if e := h.col.wait(t, "r1", fleet.EvExited); e.ExitCode != 0 || e.Forced {
		t.Fatalf("exit %+v", e)
	}

	// Everything the instance owned is gone; diagnostics survive.
	if _, err := os.Stat(filepath.Join(h.root, "r1")); !os.IsNotExist(err) {
		t.Fatalf("instance dir not removed: %v", err)
	}

	diag, err := os.ReadFile(filepath.Join(h.diag, "r1.log"))
	if err != nil || !strings.Contains(string(diag), "Running job: build") {
		t.Fatalf("diagnostics missing: %v %q", err, diag)
	}

	if strings.Contains(string(diag), "TOPSECRETJIT") {
		t.Fatal("diagnostics must never contain the JIT config")
	}

	// The cleaned event is emitted just before the instance is forgotten.
	if !pollUntil(5*time.Second, func() bool { return h.a.ActiveCount() == 0 }) {
		t.Fatal("runner not forgotten after cleanup")
	}
}

// pollUntil polls cond until it holds or d elapses.
func pollUntil(d time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return true
		}
	}

	return cond()
}

func subsequence(got, want []fleet.EventKind) bool {
	i := 0

	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}

	return i == len(want)
}

func TestStopRunningRunner(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(c *Config) {
		host := append(os.Environ(), "FAKE_RUNNER_MODE=hang")
		c.Executors["native"] = native.New(native.Options{WorkRoot: c.WorkRoot, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})
	})

	if err := h.a.Handle(context.Background(), start("r1")); err != nil {
		t.Fatal(err)
	}

	h.col.wait(t, "r1", fleet.EvReady)

	if err := h.a.Handle(context.Background(), fleet.Command{Stop: &fleet.StopRunner{RunnerID: "r1"}}); err != nil {
		t.Fatal(err)
	}

	h.col.wait(t, "r1", fleet.EvExited)
	h.col.wait(t, "r1", fleet.EvCleaned)

	if _, err := os.Stat(filepath.Join(h.root, "r1")); !os.IsNotExist(err) {
		t.Fatal("instance dir must be removed after stop")
	}
}

func TestStopUnknownRunnerConfirmsCleaned(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	_ = h.a.Handle(context.Background(), fleet.Command{Stop: &fleet.StopRunner{RunnerID: "ghost"}})
	h.col.wait(t, "ghost", fleet.EvCleaned)
}

func TestDuplicateStartIsIdempotent(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(c *Config) {
		host := append(os.Environ(), "FAKE_RUNNER_MODE=hang")
		c.Executors["native"] = native.New(native.Options{WorkRoot: c.WorkRoot, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})
	})

	for range 3 {
		if err := h.a.Handle(context.Background(), start("dup")); err != nil {
			t.Fatal(err)
		}
	}

	h.col.wait(t, "dup", fleet.EvReady)

	if h.a.ActiveCount() != 1 {
		t.Fatalf("duplicate start created %d runners", h.a.ActiveCount())
	}

	if err := h.a.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	starts := 0

	for _, k := range h.col.kinds("dup") {
		if k == fleet.EvStarted {
			starts++
		}
	}

	if starts != 1 {
		t.Fatalf("started %d times", starts)
	}
}

func TestStartFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"dist error", func(c *Config) { c.Dist = fakeDist{err: errors.New("no network")} }, "no network"},
		{"disk full", func(c *Config) {
			c.DiskFree = func(string) (resources.Bytes, error) { return resources.MiB, nil }
		}, "insufficient disk space"},
		{"disk probe error", func(c *Config) {
			c.DiskFree = func(string) (resources.Bytes, error) { return 0, errors.New("statfs failed") }
		}, "statfs failed"},
		{"min free disk", func(c *Config) { c.MinFreeDisk = 1000 * resources.GiB }, "insufficient disk space"},
		{"missing listener", func(c *Config) { c.Dist = fakeDist{dir: t.TempDir()} }, "listener not found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, tt.mutate)
			if err := h.a.Handle(context.Background(), start("bad")); err != nil {
				t.Fatal(err)
			}

			e := h.col.wait(t, "bad", fleet.EvStartFailed)
			if !strings.Contains(e.Error, tt.want) {
				t.Fatalf("error %q does not contain %q", e.Error, tt.want)
			}

			// Cleanup follows StartFailed; wait for it before inspecting the disk.
			h.col.wait(t, "bad", fleet.EvCleaned)

			if _, err := os.Stat(filepath.Join(h.root, "bad")); !os.IsNotExist(err) {
				t.Fatal("failed provisioning must not leave an instance dir")
			}
		})
	}
}

func TestInvalidRequestsRejected(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	bad := start("../escape")
	if err := h.a.Handle(context.Background(), bad); err == nil {
		t.Fatal("path traversal id must be rejected")
	}

	unknown := start("x")
	unknown.Start.Executor = "container"

	if err := h.a.Handle(context.Background(), unknown); err == nil {
		t.Fatal("unavailable executor must be rejected, not silently replaced")
	}

	if err := h.a.Handle(context.Background(), fleet.Command{}); err == nil {
		t.Fatal("empty command must be rejected")
	}
}

// flakyCleanup fails Cleanup a few times to exercise reporting and retry.
type flakyCleanup struct {
	executor.Executor
	failures atomic.Int32
}

func (f *flakyCleanup) Cleanup(ctx context.Context, id string) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("device busy")
	}

	return f.Executor.Cleanup(ctx, id)
}

func TestCleanupFailureIsReportedAndRetried(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(c *Config) {
		f := &flakyCleanup{Executor: c.Executors["native"]}
		f.failures.Store(2)
		c.Executors["native"] = f
	})

	_ = h.a.Handle(context.Background(), start("r1"))

	h.col.wait(t, "r1", fleet.EvCleaned)

	var fails int

	for _, k := range h.col.kinds("r1") {
		if k == fleet.EvCleanupFail {
			fails++
		}
	}

	if fails != 2 {
		t.Fatalf("expected 2 reported cleanup failures before success, got %d (%v)", fails, h.col.kinds("r1"))
	}

	if _, err := os.Stat(filepath.Join(h.root, "r1")); !os.IsNotExist(err) {
		t.Fatal("dir must be removed once cleanup finally succeeds")
	}
}

func TestParallelRunners(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	const n = 6

	for i := range n {
		if err := h.a.Handle(context.Background(), start("p"+string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}

	for i := range n {
		h.col.wait(t, "p"+string(rune('a'+i)), fleet.EvCleaned)
	}

	entries, _ := os.ReadDir(h.root)
	if len(entries) != 0 {
		t.Fatalf("leftover instance dirs: %v", entries)
	}
}

func TestRecoverCleansStaleInstances(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)

	stale := filepath.Join(h.root, "old1")
	if err := os.MkdirAll(filepath.Join(stale, "ro"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Read-only content (like a Go module cache) must not block cleanup.
	_ = os.WriteFile(filepath.Join(stale, "ro", "f"), []byte("x"), 0o400)
	_ = os.Chmod(filepath.Join(stale, "ro"), 0o500)

	// Entries that are not valid instance ids are never touched.
	foreign := filepath.Join(h.root, "not valid!")
	_ = os.MkdirAll(foreign, 0o750)

	cleaned, err := h.a.Recover(context.Background())
	if err != nil || len(cleaned) != 1 || cleaned[0] != "old1" {
		t.Fatalf("%v %v", cleaned, err)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale dir not removed")
	}

	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("recover must not touch directories it does not own")
	}
}

func TestShutdownStopsAllRunners(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(c *Config) {
		host := append(os.Environ(), "FAKE_RUNNER_MODE=hang")
		c.Executors["native"] = native.New(native.Options{WorkRoot: c.WorkRoot, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})
	})

	for _, id := range []string{"a1", "a2", "a3"} {
		_ = h.a.Handle(context.Background(), start(id))
	}

	for _, id := range []string{"a1", "a2", "a3"} {
		h.col.wait(t, id, fleet.EvReady)
	}

	if err := h.a.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"a1", "a2", "a3"} {
		h.col.wait(t, id, fleet.EvCleaned)
	}

	if h.a.ActiveCount() != 0 {
		t.Fatal("runners remain after shutdown")
	}
}

func TestReadyFallback(t *testing.T) {
	t.Parallel()

	// "ok" mode never prints the Listening marker, so readiness must come from the fallback.
	h := newHarness(t, func(c *Config) {
		host := append(os.Environ(), "FAKE_RUNNER_MODE=ok", "FAKE_RUNNER_DELAY=1500ms")
		c.Executors["native"] = native.New(native.Options{WorkRoot: c.WorkRoot, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE", "FAKE_RUNNER_DELAY"}})
		c.ReadyFallback = 300 * time.Millisecond
	})

	_ = h.a.Handle(context.Background(), start("fb"))
	h.col.wait(t, "fb", fleet.EvReady)
}

func TestSnapshot(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(c *Config) {
		host := append(os.Environ(), "FAKE_RUNNER_MODE=hang")
		c.Executors["native"] = native.New(native.Options{WorkRoot: c.WorkRoot, HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})
	})

	_ = h.a.Handle(context.Background(), start("s2"))
	_ = h.a.Handle(context.Background(), start("s1"))

	h.col.wait(t, "s1", fleet.EvReady)
	h.col.wait(t, "s2", fleet.EvReady)

	// Events are emitted just before the phase is recorded: poll briefly.
	var rep fleet.Report

	ok := pollUntil(5*time.Second, func() bool {
		rep = h.a.Snapshot()

		return len(rep.Runners) == 2 && rep.Runners[0].RunnerID == "s1" && rep.Runners[0].Phase == fleet.EvReady && rep.Runners[1].Phase == fleet.EvReady
	})
	if !ok {
		t.Fatalf("%+v", rep)
	}

	_ = h.a.Shutdown(context.Background())
}

// The capacity a node reports follows its free disk: a volume filled by other
// workloads after start-up must not keep attracting runners.
func TestSnapshotReportsCurrentDiskCapacity(t *testing.T) {
	t.Parallel()

	var (
		free atomic.Int64
		fail atomic.Bool
	)

	free.Store(int64(50 * resources.GiB))

	h := newHarness(t, func(c *Config) {
		c.DiskFree = func(string) (resources.Bytes, error) {
			if fail.Load() {
				return 0, errors.New("statfs failed")
			}

			return resources.Bytes(free.Load()), nil
		}
	})

	// Host: 8 CPUs, 16GiB; reserve: 1 CPU, 1GiB memory, 1GiB disk.
	want := resources.Spec{CPU: resources.Cores(7), Memory: 15 * resources.GiB, Disk: 49 * resources.GiB}
	if rep := h.a.Snapshot(); rep.Capacity == nil || *rep.Capacity != want {
		t.Fatalf("capacity = %+v, want %+v", rep.Capacity, want)
	}

	free.Store(int64(512 * resources.MiB)) // below the reserve: nothing to offer
	if got := h.a.Info().Capacity.Disk; got != 0 {
		t.Fatalf("Info disk = %s, want 0", got)
	}

	// Disk already reserved by this node's runners is not subtracted twice.
	if got := h.a.currentCapacity(10*resources.GiB, 4*resources.GiB).Disk; got != 13*resources.GiB {
		t.Fatalf("with held runners: %s", got)
	}

	fail.Store(true)

	if rep := h.a.Snapshot(); rep.Capacity != nil {
		t.Fatal("capacity reported without a disk reading")
	}

	if got := h.a.Info().Capacity.Disk; got != 99*resources.GiB {
		t.Fatalf("Info falls back to the start-up capacity, got %s", got)
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()

	if _, err := New(context.Background(), Config{}); err == nil {
		t.Fatal("want error")
	}

	if _, err := New(context.Background(), Config{NodeID: "n", WorkRoot: t.TempDir()}); err == nil {
		t.Fatal("Emit is required")
	}
}

func TestWithinGuard(t *testing.T) {
	t.Parallel()

	root := filepath.Join(string(filepath.Separator), "work")

	for p, want := range map[string]bool{
		filepath.Join(root, "a"):           true,
		filepath.Join(root, "a", "b"):      true,
		root:                               false,
		filepath.Dir(root):                 false,
		filepath.Join(root, "..", "other"): false,
		root + "x":                         false,
		string(filepath.Separator):         false,
	} {
		if got := within(root, p); got != want {
			t.Errorf("within(%q,%q)=%v want %v", root, p, got, want)
		}
	}

	if err := removeInstanceDir(root, filepath.Dir(root)); err == nil {
		t.Fatal("must refuse to delete outside the work root")
	}
}

func TestOutputWriter(t *testing.T) {
	t.Parallel()

	var ready, job int

	var sink strings.Builder

	w := &outputWriter{dst: &sink, secrets: []string{"s3cr3t"}, onReady: func() { ready++ }, onJob: func() { job++ }}

	// Markers split across writes must still be detected.
	_, _ = w.Write([]byte("start s3cr3t line\n2026: Listening for"))
	_, _ = w.Write([]byte(" Jobs\n2026: Running job: x\npartial"))

	if ready != 1 || job != 1 {
		t.Fatalf("ready=%d job=%d", ready, job)
	}

	if strings.Contains(sink.String(), "s3cr3t") || !strings.Contains(sink.String(), "[REDACTED]") {
		t.Fatalf("redaction failed: %q", sink.String())
	}
}

// The ready marker can be read before run() reports Started: the agent still
// emits a complete, ordered sequence and never moves backwards.
func TestEarlyReadyKeepsSequenceOrdered(t *testing.T) {
	t.Parallel()

	var got []fleet.EventKind

	a := &Agent{}
	a.cfg.Emit = func(e fleet.Event) { got = append(got, e.Kind) }
	l := &local{id: "r"}

	a.emit(l, fleet.EvPreparing, nil)
	a.emit(l, fleet.EvReady, nil)   // output reader first
	a.emit(l, fleet.EvStarted, nil) // run() late: dropped
	a.emit(l, fleet.EvRunning, nil)

	want := []fleet.EventKind{fleet.EvPreparing, fleet.EvStarted, fleet.EvReady, fleet.EvRunning}
	if !slices.Equal(got, want) || l.phase != fleet.EvRunning {
		t.Fatalf("events %v (phase %s), want %v", got, l.phase, want)
	}
}

// fillCache writes n files of 100 bytes last used age ago.
func fillCache(t *testing.T, dir, prefix string, n int, age time.Duration) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	at := time.Now().Add(-age)

	for i := range n {
		p := filepath.Join(dir, prefix+strconv.Itoa(i))
		if err := os.WriteFile(p, make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func cacheSize(t *testing.T, dir string) int64 {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var n int64

	for _, e := range entries {
		info, err := e.Info()
		if err == nil {
			n += info.Size()
		}
	}

	return n
}

func waitCacheSize(t *testing.T, dir string, atMost int64) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for cacheSize(t, dir) > atMost {
		if time.Now().After(deadline) {
			t.Fatalf("cache still holds %d bytes, want at most %d", cacheSize(t, dir), atMost)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestCachesAreTrimmedAtStartAndAfterJobs(t *testing.T) {
	t.Parallel()

	cache := filepath.Join(t.TempDir(), "cache")
	fillCache(t, cache, "old", 5, 3*time.Hour)

	h := newHarness(t, func(c *Config) {
		c.Caches = []CacheLimit{{Path: cache, MaxSize: 300}}
		c.TrimInterval = time.Hour // only the start and the end of jobs trigger a trim here
		c.trimGap = time.Millisecond
	})

	waitCacheSize(t, cache, 270) // 500 bytes against 300: back to 90% of the limit

	fillCache(t, cache, "more", 5, 2*time.Hour)

	if err := h.a.Handle(context.Background(), start("r1")); err != nil {
		t.Fatal(err)
	}

	h.col.wait(t, "r1", fleet.EvCleaned)
	waitCacheSize(t, cache, 270)
}

func TestCacheTrimKeepsRecentFilesWhileJobsRun(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	cache := filepath.Join(t.TempDir(), "cache")
	h.a.cfg.Caches = []CacheLimit{{Path: cache, MaxSize: 50}} // set after New: no background loop

	fillCache(t, cache, "old", 1, 3*time.Hour)
	fillCache(t, cache, "recent", 1, 10*time.Minute)

	h.a.mu.Lock()
	h.a.runners["busy"] = &local{id: "busy"}
	h.a.mu.Unlock()

	h.a.trimCaches(context.Background())

	if _, err := os.Stat(filepath.Join(cache, "old0")); !os.IsNotExist(err) {
		t.Fatal("an old file survived")
	}

	if _, err := os.Stat(filepath.Join(cache, "recent0")); err != nil {
		t.Fatal("a file used in the last hour was deleted while a job runs")
	}

	h.a.mu.Lock()
	delete(h.a.runners, "busy")
	h.a.mu.Unlock()

	h.a.trimCaches(context.Background())

	if cacheSize(t, cache) != 0 {
		t.Fatal("an idle machine keeps its cache over the limit")
	}
}

// A build tree inside a limited cache is reported once, not at every trim.
func TestCacheTrimReportsABuildTreeOnce(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	cache := filepath.Join(t.TempDir(), "cache")
	h.a.cfg.Caches = []CacheLimit{{Path: cache, MaxSize: 50}} // set after New: no background loop

	var logs bytes.Buffer

	h.a.log = slog.New(slog.NewTextHandler(&logs, nil))

	fillCache(t, filepath.Join(cache, "bazel-output"), "f", 3, 3*time.Hour)

	if err := os.WriteFile(filepath.Join(cache, "bazel-output", "DO_NOT_BUILD_HERE"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	h.a.trimCaches(context.Background())
	h.a.trimCaches(context.Background())

	if n := strings.Count(logs.String(), "leaves a build tree alone"); n != 1 {
		t.Fatalf("reported %d times:\n%s", n, logs.String())
	}

	if got := cacheSize(t, filepath.Join(cache, "bazel-output")); got != 300 {
		t.Fatalf("the build tree was trimmed: %d of its 300 bytes left", got)
	}
}

func TestStartingRunnerInterruptsIdleTrim(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	ctx, stop := context.WithCancel(context.Background())

	h.a.mu.Lock()
	h.a.trimStop = stop
	h.a.mu.Unlock()

	if err := h.a.Handle(context.Background(), start("r1")); err != nil {
		t.Fatal(err)
	}

	if ctx.Err() == nil {
		t.Fatal("an idle-time trim kept running while a runner starts")
	}

	h.col.wait(t, "r1", fleet.EvCleaned)
}
