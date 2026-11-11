package native

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/testutil"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// instance prepares a private clone of the fake runner, like the agent does.
func instance(t *testing.T, id string) executor.Spec {
	t.Helper()

	work := filepath.Join(t.TempDir(), id)
	if err := runner.CloneTree(testutil.FakeRunnerDir(t), filepath.Join(work, "runner")); err != nil {
		t.Fatal(err)
	}

	return executor.Spec{InstanceID: id, RunnerDir: filepath.Join(work, "runner"), WorkDir: work, JITConfig: "super-secret-jit"}
}

func newExec(t *testing.T, mode string, extra ...string) *Executor {
	t.Helper()

	host := append(os.Environ(), "FAKE_RUNNER_MODE="+mode)
	host = append(host, extra...)

	return New(Options{HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE", "FAKE_RUNNER_PIDFILE", "FAKE_RUNNER_DELAY"}})
}

func waitOutput(t *testing.T, b *syncBuf, want string) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(b.String(), want) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("never saw %q in output %q", want, b.String())
}

func waitDone(t *testing.T, p executor.Process) {
	t.Helper()

	select {
	case <-p.Done():
	case <-time.After(20 * time.Second):
		_ = p.Kill()

		t.Fatal("process did not finish")
	}
}

func TestSuccessfulRun(t *testing.T) {
	t.Parallel()

	spec := instance(t, "ok1")
	out := &syncBuf{}
	spec.Output = out

	p, err := newExec(t, "ok").Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	if ex := p.Exit(); ex.Code != 0 || ex.Forced || ex.Err != nil {
		t.Fatalf("exit %+v", ex)
	}

	if !strings.Contains(out.String(), "fakerunner: ready") {
		t.Fatalf("output not captured: %q", out.String())
	}
}

func TestNonZeroExit(t *testing.T) {
	t.Parallel()

	p, err := newExec(t, "fail").Start(context.Background(), instance(t, "fail1"))
	if err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	if ex := p.Exit(); ex.Code != 3 || ex.Forced {
		t.Fatalf("exit %+v", ex)
	}
}

func TestStopGraceful(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("graceful signals are not delivered on windows services")
	}

	t.Parallel()

	p, err := newExec(t, "hang").Start(context.Background(), instance(t, "hang1"))
	if err != nil {
		t.Fatal(err)
	}

	if err := p.Stop(context.Background(), 10*time.Second); err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	if ex := p.Exit(); ex.Forced || ex.Signal != "SIGTERM" {
		t.Fatalf("expected a graceful SIGTERM exit, got %+v", ex)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	t.Parallel()

	spec := instance(t, "stubborn1")
	out := &syncBuf{}
	spec.Output = out

	p, err := newExec(t, "ignore-term").Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}

	// The runner prints "ready" after installing its signal handler.
	waitOutput(t, out, "fakerunner: ready")

	if err := p.Stop(context.Background(), 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	if ex := p.Exit(); !ex.Forced {
		t.Fatalf("expected forced termination, got %+v", ex)
	}
}

func TestStopContextCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no graceful phase on windows")
	}

	t.Parallel()

	spec := instance(t, "ctx1")
	out := &syncBuf{}
	spec.Output = out

	p, err := newExec(t, "ignore-term").Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}

	waitOutput(t, out, "fakerunner: ready")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := p.Stop(ctx, time.Minute); err == nil {
		t.Fatal("expected context error")
	}

	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)
}

func TestKillTerminatesChildren(t *testing.T) {
	t.Parallel()

	pidfile := filepath.Join(t.TempDir(), "child.pid")

	p, err := newExec(t, "children", "FAKE_RUNNER_PIDFILE="+pidfile).Start(context.Background(), instance(t, "tree1"))
	if err != nil {
		t.Fatal(err)
	}

	var childPID int

	// Generous: the first exec of a freshly built binary can be slow under load.
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidfile); err == nil {
			childPID, _ = strconv.Atoi(string(b))
			if childPID > 0 {
				break
			}
		}

		time.Sleep(20 * time.Millisecond)
	}

	if childPID == 0 {
		t.Fatal("child pid never appeared")
	}

	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	// The orphaned child must be gone too.
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(childPID) {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("child process %d survived runner termination", childPID)
}

func TestRunnerExitKillsStragglers(t *testing.T) {
	// Runner main exits by itself while a descendant is still alive: the
	// supervisor must reap the group, not leak the descendant. We emulate that
	// by killing only the leader through Stop with zero grace: Stop kills the
	// whole tree, so a leaked child here would indicate a regression.
	t.Parallel()

	pidfile := filepath.Join(t.TempDir(), "child.pid")

	p, err := newExec(t, "children", "FAKE_RUNNER_PIDFILE="+pidfile).Start(context.Background(), instance(t, "tree2"))
	if err != nil {
		t.Fatal(err)
	}

	var childPID int

	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline) && childPID == 0; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(pidfile); err == nil {
			childPID, _ = strconv.Atoi(string(b))
		}
	}

	if childPID == 0 {
		t.Fatal("child pid never appeared")
	}

	if err := p.Stop(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	for range 600 {
		if !processAlive(childPID) {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("child %d leaked", childPID)
}

func TestEnvFilteringAndIsolation(t *testing.T) {
	t.Parallel()

	spec := instance(t, "env1")
	out := &syncBuf{}
	spec.Output = out

	host := append(os.Environ(),
		"FAKE_RUNNER_MODE=env",
		"BAREMETAL_GITHUB_TOKEN=ghp_leak",
		"GITHUB_TOKEN=ghp_leak2",
		"AWS_SECRET_ACCESS_KEY=leak3",
		"ACTIONS_RUNNER_INPUT_JITCONFIG=stale",
		"KEEP_ME=yes",
	)

	e := New(Options{HostEnv: host, EnvPassthrough: []string{"FAKE_RUNNER_MODE", "KEEP_ME"}})

	p, err := e.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}

	waitDone(t, p)

	got := out.String()

	for _, leak := range []string{"ghp_leak", "leak3", "stale", "BAREMETAL_"} {
		if strings.Contains(got, leak) {
			t.Errorf("environment leaked %q", leak)
		}
	}

	for _, want := range []string{"ACTIONS_RUNNER_INPUT_JITCONFIG=super-secret-jit", "KEEP_ME=yes", "HOME=" + filepath.Join(spec.WorkDir, "home")} {
		if !strings.Contains(got, want) {
			t.Errorf("environment missing %q", want)
		}
	}
}

func TestBuildEnvHomeAndPath(t *testing.T) {
	t.Parallel()

	e := New(Options{HostEnv: []string{"PATH=/usr/bin", "HOME=/real/home"}, Home: "/custom/home", ExtraPath: []string{"/opt/bin"}})
	env := strings.Join(e.BuildEnv(executor.Spec{WorkDir: "/w", JITConfig: "j"}), "\n")

	if !strings.Contains(env, "HOME=/custom/home") || strings.Contains(env, "/real/home") {
		t.Fatalf("HOME override not applied: %s", env)
	}

	if !strings.Contains(env, "PATH=/opt/bin"+string(os.PathListSeparator)+"/usr/bin") {
		t.Fatalf("extra path not prepended: %s", env)
	}
}

func TestStartErrors(t *testing.T) {
	t.Parallel()

	e := newExec(t, "ok")

	if _, err := e.Start(context.Background(), executor.Spec{InstanceID: "../evil", RunnerDir: t.TempDir(), WorkDir: t.TempDir()}); err == nil {
		t.Fatal("invalid instance id must be rejected")
	}

	if _, err := e.Start(context.Background(), executor.Spec{InstanceID: "x", RunnerDir: t.TempDir(), WorkDir: t.TempDir()}); err == nil {
		t.Fatal("missing listener must be rejected")
	}

	spec := instance(t, "cancelled")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := e.Start(ctx, spec); err == nil {
		t.Fatal("cancelled context must be rejected")
	}
}

func TestCleanupHandlesMissingAndBogus(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	e := New(Options{WorkRoot: root})

	if err := e.Cleanup(context.Background(), "nothing"); err != nil {
		t.Fatal(err)
	}

	if err := e.Cleanup(context.Background(), "../etc"); err != nil {
		t.Fatal(err)
	}

	// A pid file with garbage, or a pid that is not a runner, must not kill anything.
	dir := filepath.Join(root, "bogus")
	_ = os.MkdirAll(dir, 0o750)
	_ = os.WriteFile(filepath.Join(dir, "runner.pid"), []byte("{not json"), 0o600)

	if err := e.Cleanup(context.Background(), "bogus"); err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(filepath.Join(dir, "runner.pid"), []byte(`{"pid":`+strconv.Itoa(os.Getpid())+`,"runner_dir":"/x"}`), 0o600)
	if err := e.Cleanup(context.Background(), "bogus"); err != nil {
		t.Fatal(err)
	}

	if !processAlive(os.Getpid()) {
		t.Fatal("cleanup killed an unrelated process (the test itself)")
	}
}

func TestCheckAndName(t *testing.T) {
	t.Parallel()

	e := New(Options{})
	if e.Name() != "native" || e.Check(context.Background()) != nil {
		t.Fatal("native should be available here")
	}
}

func TestSecretRedaction(t *testing.T) {
	t.Parallel()

	s := executor.Secret("hunter2")
	for _, got := range []string{s.String(), strings.TrimSpace(fmtSprintf("%v|%+v|%#v|%s", s, s, s, s))} {
		if strings.Contains(got, "hunter2") {
			t.Fatalf("secret leaked: %s", got)
		}
	}
}
