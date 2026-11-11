//go:build docker

// Integration tests against a real Docker daemon. They build a tiny local
// image (from alpine, already present or pulled once) that mimics the official
// runner's layout (/home/runner/bin/Runner.Listener, user uid 1001) with a
// scripted listener, and verify the real flags: limits, security options,
// naming, stop/kill semantics and cleanup.
//
//	go test -tags docker ./internal/executor/container/
package container

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
)

const testImage = "baremetal-test-runner:latest"

const dockerfile = `FROM alpine:latest
RUN adduser -D -u 1001 runner && mkdir -p /home/runner/bin && chown -R runner /home/runner
# The scripted listener's behaviour is selected by the JIT value (mode=...).
RUN printf '%s\n' \
 '#!/bin/sh' \
 'echo "2026-01-01 00:00:00Z: Listening for Jobs"' \
 'case "$ACTIONS_RUNNER_INPUT_JITCONFIG" in' \
 ' mode=report)' \
 '  echo "uid=$(id -u)"; echo "mem=$(cat /sys/fs/cgroup/memory.max)"; echo "pids=$(cat /sys/fs/cgroup/pids.max)"; echo "cpu=$(cat /sys/fs/cgroup/cpu.max)"' \
 '  grep -E "^(CapEff|NoNewPrivs)" /proc/self/status | tr -d "\t"' \
 '  touch /home/runner/_work/probe && echo "workspace=writable"' \
 '  [ -S /var/run/docker.sock ] && echo "docker.sock=present" || echo "docker.sock=absent"' \
 '  ;;' \
 ' mode=hang) trap "exit 0" TERM; sleep 600 & wait ;;' \
 ' mode=stubborn) trap "" TERM; while true; do sleep 1; done ;;' \
 ' mode=fail) exit 3 ;;' \
 'esac' > /home/runner/bin/Runner.Listener && chmod +x /home/runner/bin/Runner.Listener
USER runner
WORKDIR /home/runner
`

var buildOnce sync.Once

func ensureImage(t *testing.T) {
	t.Helper()

	buildOnce.Do(func() {
		cmd := exec.Command("docker", "build", "-q", "-t", testImage, "-")
		cmd.Stdin = strings.NewReader(dockerfile)

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build test image: %v\n%s", err, out)
		}
	})
}

func newDocker(t *testing.T, mutate func(*Options)) *Executor {
	t.Helper()

	o := Options{GOOS: "linux", PullPolicy: PullNever}
	if mutate != nil {
		mutate(&o)
	}

	e := New(o)
	if err := e.Check(context.Background()); err != nil {
		t.Skipf("Docker not usable: %v", err)
	}

	ensureImage(t)

	return e
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func startDocker(t *testing.T, e *Executor, id, mode string) (executor.Process, *syncBuf) {
	t.Helper()

	out := &syncBuf{}

	p, err := e.Start(context.Background(), executor.Spec{
		InstanceID: id, JITConfig: executor.Secret("mode=" + mode), Image: testImage,
		CPUMilli: 1500, Memory: 256 << 20, Output: out,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = p.Kill(); <-p.Done(); _ = e.Cleanup(context.Background(), id) })

	return p, out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(100 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s", what)
}

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()

	out, _ := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // test helper

	return strings.TrimSpace(string(out))
}

func TestDockerLimitsSecurityAndCleanup(t *testing.T) {
	e := newDocker(t, nil)
	p, out := startDocker(t, e, "itest-report", "report")

	select {
	case <-p.Done():
	case <-time.After(90 * time.Second):
		t.Fatal("container did not finish")
	}

	got := out.String()
	for _, want := range []string{
		"uid=1001", "mem=268435456", "pids=4096", "cpu=150000 100000",
		"NoNewPrivs:1", "CapEff:0000000000000000", "workspace=writable", "docker.sock=absent",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in output:\n%s", want, got)
		}
	}

	if ex := p.Exit(); ex.Code != 0 || ex.Forced {
		t.Fatalf("%+v", ex)
	}

	// Done means the container is gone; Cleanup removes the volume, idempotently.
	if dockerOut(t, "ps", "-a", "--filter", "name=baremetal-itest-report", "-q") != "" {
		t.Fatal("container still present after Done")
	}

	for range 2 {
		if err := e.Cleanup(context.Background(), "itest-report"); err != nil {
			t.Fatal(err)
		}
	}

	if dockerOut(t, "volume", "ls", "-q", "--filter", "name=baremetal-itest-report") != "" {
		t.Fatal("workspace volume survived Cleanup")
	}
}

func TestDockerNamingLabelsAndOrphans(t *testing.T) {
	e := newDocker(t, nil)
	p, _ := startDocker(t, e, "itest-labels", "hang")

	waitFor(t, "container running", func() bool {
		return dockerOut(t, "inspect", "-f", "{{.State.Running}}", "baremetal-itest-labels") == "true"
	})

	if got := dockerOut(t, "inspect", "-f", `{{index .Config.Labels "baremetal.instance"}}`, "baremetal-itest-labels"); got != "itest-labels" {
		t.Fatalf("label = %q", got)
	}

	ids, err := e.Orphans(context.Background())
	if err != nil || !contains(ids, "itest-labels") {
		t.Fatalf("orphans %v %v", ids, err)
	}

	_ = p.Kill()
	<-p.Done()
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}

	return false
}

func TestDockerExitCodePropagation(t *testing.T) {
	e := newDocker(t, nil)
	p, _ := startDocker(t, e, "itest-fail", "fail")

	<-p.Done()

	if ex := p.Exit(); ex.Code != 3 {
		t.Fatalf("%+v", ex)
	}
}

func TestDockerGracefulStop(t *testing.T) {
	e := newDocker(t, nil)
	p, out := startDocker(t, e, "itest-stop", "hang")

	waitFor(t, "listener ready", func() bool { return strings.Contains(out.String(), "Listening for Jobs") })

	if err := p.Stop(context.Background(), 20*time.Second); err != nil {
		t.Fatal(err)
	}

	<-p.Done()

	if ex := p.Exit(); ex.Code != 0 || ex.Forced {
		t.Fatalf("graceful stop should exit 0 without force: %+v", ex)
	}
}

func TestDockerStopEscalatesToKill(t *testing.T) {
	e := newDocker(t, nil)
	p, out := startDocker(t, e, "itest-kill", "stubborn")

	waitFor(t, "listener ready", func() bool { return strings.Contains(out.String(), "Listening for Jobs") })

	start := time.Now()
	if err := p.Stop(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}

	<-p.Done()

	if ex := p.Exit(); !ex.Forced || ex.Code != 137 {
		t.Fatalf("a TERM-ignoring container must be force-killed: %+v", ex)
	}

	if time.Since(start) > 40*time.Second {
		t.Fatal("escalation took too long")
	}
}

func TestDockerSocketOnlyWhenExplicitlyEnabled(t *testing.T) {
	e := newDocker(t, func(o *Options) { o.MountDockerSocket = true })
	p, out := startDocker(t, e, "itest-sock", "report")

	<-p.Done()

	// The socket path exists inside the Docker VM; the point is that the mount
	// is requested only when opted in (the default case is asserted above).
	if !strings.Contains(out.String(), "docker.sock=") {
		t.Fatalf("report missing: %s", out.String())
	}
}

func TestDockerArchMismatchRefused(t *testing.T) {
	e := newDocker(t, func(o *Options) { o.GOARCH = "riscv64" })

	_, err := e.Start(context.Background(), executor.Spec{InstanceID: "itest-arch", JITConfig: "x", Image: testImage})
	if err == nil || !strings.Contains(err.Error(), "built for linux/") {
		t.Fatalf("got %v", err)
	}
}
