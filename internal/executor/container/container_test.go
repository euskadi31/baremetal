package container

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
)

// ---- fakes ----

type call struct {
	args []string
	env  []string
}

type fakeEngine struct {
	mu       sync.Mutex
	calls    []call
	handlers map[string]func(args []string) ([]byte, error)
	client   *fakeClient
	started  []call
	startErr error
}

func newEngine() *fakeEngine {
	return &fakeEngine{handlers: map[string]func([]string) ([]byte, error){}}
}

func (f *fakeEngine) on(key string, h func(args []string) ([]byte, error)) {
	f.mu.Lock()
	f.handlers[key] = h
	f.mu.Unlock()
}

func (f *fakeEngine) Output(_ context.Context, env []string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, call{args: args, env: env})

	key := args[0]
	if len(args) > 1 && (args[0] == "image" || args[0] == "volume") {
		key = args[0] + " " + args[1]
	}

	h := f.handlers[key]
	f.mu.Unlock()

	if h == nil {
		return nil, nil
	}

	return h(args)
}

func (f *fakeEngine) Start(env []string, out io.Writer, args ...string) (client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.started = append(f.started, call{args: args, env: env})

	if f.startErr != nil {
		return nil, f.startErr
	}

	f.client = newFakeClient(out)

	return f.client, nil
}

func (f *fakeEngine) called(key string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []call

	for _, c := range f.calls {
		k := c.args[0]
		if len(c.args) > 1 && (c.args[0] == "image" || c.args[0] == "volume") {
			k += " " + c.args[1]
		}

		if k == key {
			out = append(out, c)
		}
	}

	return out
}

type fakeClient struct {
	out    io.Writer
	done   chan struct{}
	err    error
	killed chan struct{}
	once   sync.Once
}

func newFakeClient(out io.Writer) *fakeClient {
	return &fakeClient{out: out, done: make(chan struct{}), killed: make(chan struct{})}
}

func (c *fakeClient) finish(err error) { c.once.Do(func() { c.err = err; close(c.done) }) }
func (c *fakeClient) Wait() error      { <-c.done; return c.err }
func (c *fakeClient) Kill() error      { close(c.killed); c.finish(errors.New("killed")); return nil }
func (c *fakeClient) PID() int         { return 4242 }

type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

func ok(s string) func([]string) ([]byte, error) {
	return func([]string) ([]byte, error) { return []byte(s), nil }
}

func fail(s string) func([]string) ([]byte, error) {
	return func([]string) ([]byte, error) { return []byte(s), errors.New("exit status 1") }
}

func newExec(f *fakeEngine, mutate func(*Options)) *Executor {
	o := Options{
		Commander: func(string) commander { return f },
		LookPath:  func(n string) (string, error) { return "/usr/bin/" + n, nil },
		GOOS:      "linux", GOARCH: "arm64",
		DockerSocket: "/nonexistent/docker.sock",
	}
	if mutate != nil {
		mutate(&o)
	}

	return New(o)
}

func goodEngine() *fakeEngine {
	f := newEngine()
	f.on("image inspect", ok("linux/arm64\n"))
	f.on("inspect", ok("exited 0 false\n"))

	return f
}

func spec() executor.Spec {
	return executor.Spec{InstanceID: "r1", JITConfig: "SUPER-SECRET-JIT", CPUMilli: 2500, Memory: 4 << 30, Image: "example.com/runner:1"}
}

// ---- Check ----

func TestCheck(t *testing.T) {
	t.Parallel()

	t.Run("ok", func(t *testing.T) {
		t.Parallel()

		f := newEngine()
		f.on("info", ok("Server Version: 29\nSecurity Options:\n  name=rootless\n"))

		if err := newExec(f, nil).Check(context.Background()); err != nil {
			t.Fatal(err)
		}
	})

	cases := map[string]struct {
		mutate func(*Options)
		engine func() *fakeEngine
		want   string
	}{
		"not linux": {func(o *Options) { o.GOOS = "darwin" }, newEngine, "only supported on Linux"},
		"no binary": {func(o *Options) { o.LookPath = func(string) (string, error) { return "", errors.New("nope") } }, newEngine, "no docker or podman binary"},
		"daemon down": {nil, func() *fakeEngine {
			f := newEngine()
			f.on("info", fail("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"))

			return f
		}, "daemon is not reachable"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := newExec(tc.engine(), tc.mutate).Check(context.Background())
			if !errors.Is(err, executor.ErrUnavailable) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want ErrUnavailable containing %q", err, tc.want)
			}
		})
	}
}

func TestRuntimeSelection(t *testing.T) {
	t.Parallel()

	var looked []string

	lp := func(n string) (string, error) {
		looked = append(looked, n)
		if n == "podman" {
			return "/usr/bin/podman", nil
		}

		return "", errors.New("missing")
	}

	f := newEngine()
	e := newExec(f, func(o *Options) { o.LookPath = lp })

	if _, err := e.resolve(); err != nil || !slices.Equal(looked, []string{"docker", "podman"}) {
		t.Fatalf("auto must try docker then podman: %v %v", looked, err)
	}

	looked = nil
	e = newExec(f, func(o *Options) { o.LookPath = lp; o.Runtime = "docker" })

	if _, err := e.resolve(); err == nil || !errors.Is(err, executor.ErrUnavailable) || len(looked) != 1 {
		t.Fatalf("explicit docker must not fall back to podman: %v %v", looked, err)
	}
}

func TestIsRootless(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]bool{"name=rootless": true, "rootless: true": true, "rootless: false": false, "name=seccomp": false} {
		if isRootless(in) != want {
			t.Errorf("isRootless(%q) != %v", in, want)
		}
	}
}

// ---- argv ----

func TestRunArgsSecurityAndLimits(t *testing.T) {
	t.Parallel()

	e := newExec(newEngine(), nil)
	args := e.runArgs(spec(), "example.com/runner:1", "baremetal-r1", "baremetal-r1", runnerHome+"/_work")
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--name baremetal-r1", "--label baremetal.instance=r1", "--label baremetal.managed=true", "--init",
		"--security-opt no-new-privileges", "--cap-drop ALL", "--pids-limit 4096",
		"--cpus 2.500", "--memory 4294967296", "--memory-swap 4294967296",
		"-v baremetal-r1:/home/runner/_work", "-e ACTIONS_RUNNER_INPUT_JITCONFIG ",
		"--entrypoint /home/runner/bin/Runner.Listener example.com/runner:1 run",
	} {
		if !strings.Contains(joined+" ", want) {
			t.Errorf("missing %q in: %s", want, joined)
		}
	}

	for _, banned := range []string{"--privileged", "docker.sock", "SUPER-SECRET-JIT"} {
		if strings.Contains(joined, banned) {
			t.Errorf("unexpected %q in default argv: %s", banned, joined)
		}
	}

	// The JIT variable is passed by name only: the next element must not be a value.
	i := slices.Index(args, "ACTIONS_RUNNER_INPUT_JITCONFIG")
	if i < 1 || args[i-1] != "-e" {
		t.Fatalf("JIT env must be passed as `-e NAME`: %v", args)
	}

	// Image is the final positional pair, so it can never be parsed as an option.
	if args[len(args)-2] != "example.com/runner:1" || args[len(args)-1] != "run" {
		t.Fatalf("tail %v", args[len(args)-3:])
	}
}

func TestRunArgsOptIns(t *testing.T) {
	t.Parallel()

	e := newExec(newEngine(), func(o *Options) {
		o.Privileged = true
		o.MountDockerSocket = true
		o.DockerSocket = os.DevNull
		o.PidsLimit = 99
	})
	joined := strings.Join(e.runArgs(spec(), "img", "n", "v", runnerHome+"/_work"), " ")

	for _, want := range []string{"--privileged", "-v " + os.DevNull + ":/var/run/docker.sock", "--pids-limit 99"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}

	if strings.Contains(joined, "--cap-drop") {
		t.Errorf("privileged mode must not also drop caps: %s", joined)
	}

	// No limits requested → no limit flags.
	s := spec()
	s.CPUMilli, s.Memory = 0, 0

	j := strings.Join(newExec(newEngine(), nil).runArgs(s, "img", "n", "v", runnerHome+"/_work"), " ")
	if strings.Contains(j, "--cpus") || strings.Contains(j, "--memory") {
		t.Errorf("unexpected limits: %s", j)
	}
}

func TestValidImage(t *testing.T) {
	t.Parallel()

	for img, want := range map[string]bool{
		"ghcr.io/actions/actions-runner:latest": true, "alpine": true, "reg:5000/a/b@sha256:abc": true,
		"": false, "--privileged": false, "-v": false, "a b": false, "a;rm": false, "a\nb": false,
	} {
		if validImage(img) != want {
			t.Errorf("validImage(%q) != %v", img, want)
		}
	}
}

// ---- Start ----

func TestStartHappyPathPassesSecretOnlyThroughEnv(t *testing.T) {
	f := goodEngine()
	e := newExec(f, nil)

	out := &strings.Builder{}
	s := spec()
	s.Output = out

	p, err := e.Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}

	if len(f.started) != 1 {
		t.Fatalf("started %d clients", len(f.started))
	}

	st := f.started[0]
	for _, a := range st.args {
		if strings.Contains(a, "SUPER-SECRET") {
			t.Fatalf("secret in argv: %v", st.args)
		}
	}

	if !slices.Contains(st.env, "ACTIONS_RUNNER_INPUT_JITCONFIG=SUPER-SECRET-JIT") {
		t.Fatal("JIT config must reach the client through its environment")
	}

	// No other call (inspect, volume, helper run) may carry the secret either.
	for _, c := range f.calls {
		for _, a := range append(append([]string{}, c.args...), c.env...) {
			if strings.Contains(a, "SUPER-SECRET") {
				t.Fatalf("secret leaked in %v", c.args)
			}
		}
	}

	// Volume prepared before the container starts, as an unprivileged helper.
	if len(f.called("volume create")) != 1 {
		t.Fatal("workspace volume not created")
	}

	helper := f.called("run")
	if len(helper) != 1 || !slices.Contains(helper[0].args, "--cap-drop") || !slices.Contains(helper[0].args, "none") {
		t.Fatalf("volume init helper must be locked down: %v", helper)
	}

	if p.PID() != 4242 {
		t.Fatal("PID passthrough")
	}

	f.client.finish(nil)
	<-p.Done()
}

// encodedJIT builds a JIT configuration in the runner's format: base64 JSON of the settings
// files, each base64.
func encodedJIT(t *testing.T, runner map[string]any) string {
	t.Helper()

	settings, err := json.Marshal(runner)
	if err != nil {
		t.Fatal(err)
	}

	files, err := json.Marshal(map[string]string{
		".runner":                base64.StdEncoding.EncodeToString(settings),
		".credentials":           base64.StdEncoding.EncodeToString([]byte(`{"scheme":"OAuth"}`)),
		".credentials_rsaparams": base64.StdEncoding.EncodeToString([]byte(`{"d":"SUPER-SECRET-KEY"}`)),
	})
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(files)
}

// decodedJIT returns the settings files of a JIT configuration, decoded.
func decodedJIT(t *testing.T, encoded string) map[string]string {
	t.Helper()

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{}
	if err := json.Unmarshal(raw, &files); err != nil {
		t.Fatal(err)
	}

	for name, content := range files {
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			t.Fatal(err)
		}

		files[name] = string(b)
	}

	return files
}

func TestWithWorkFolder(t *testing.T) {
	t.Parallel()

	in := encodedJIT(t, map[string]any{"agentId": 7, "agentName": "r1", "workFolder": "_work"})

	out, err := withWorkFolder(in, "/var/lib/docker/volumes/baremetal-r1/_data")
	if err != nil {
		t.Fatal(err)
	}

	files := decodedJIT(t, out)

	settings := map[string]any{}
	if err := json.Unmarshal([]byte(files[".runner"]), &settings); err != nil {
		t.Fatal(err)
	}

	if settings["workFolder"] != "/var/lib/docker/volumes/baremetal-r1/_data" || settings["agentName"] != "r1" || settings["agentId"] != float64(7) {
		t.Fatalf("settings: %v", settings)
	}

	before := decodedJIT(t, in)
	for _, name := range []string{".credentials", ".credentials_rsaparams"} {
		if files[name] != before[name] {
			t.Fatalf("%s changed", name)
		}
	}

	for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte(`{"x":"SUPER-SECRET"}`))} {
		_, err := withWorkFolder(bad, "/w")
		if err == nil {
			t.Fatalf("want an error for %q", bad)
		}

		if strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Fatalf("the error leaks the configuration: %v", err)
		}
	}
}

func TestStartWithDockerSocketMountsTheWorkspaceAtItsHostPath(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("volume inspect", ok("/var/lib/docker/volumes/baremetal-r1/_data\n"))
	e := newExec(f, func(o *Options) {
		o.MountDockerSocket = true
		o.DockerSocket = os.DevNull
	})

	s := spec()
	s.JITConfig = executor.Secret(encodedJIT(t, map[string]any{"agentName": "r1", "workFolder": "_work"}))

	if _, err := e.Start(context.Background(), s); err != nil {
		t.Fatal(err)
	}

	st := f.started[0]
	if !strings.Contains(strings.Join(st.args, " "), "-v baremetal-r1:/var/lib/docker/volumes/baremetal-r1/_data") {
		t.Fatalf("workspace not mounted at its host path: %v", st.args)
	}

	var jit string

	for _, kv := range st.env {
		if v, found := strings.CutPrefix(kv, "ACTIONS_RUNNER_INPUT_JITCONFIG="); found {
			jit = v
		}
	}

	if !strings.Contains(decodedJIT(t, jit)[".runner"], `"workFolder":"/var/lib/docker/volumes/baremetal-r1/_data"`) {
		t.Fatal("the runner's work folder is not the workspace's host path")
	}

	for _, c := range f.calls {
		if strings.Contains(strings.Join(c.args, " "), "SUPER-SECRET") {
			t.Fatalf("secret leaked in %v", c.args)
		}
	}
}

func TestStartWithDockerSocketRefusesAnUnreadableMountpoint(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("volume inspect", ok("relative/path\n"))
	e := newExec(f, func(o *Options) {
		o.MountDockerSocket = true
		o.DockerSocket = os.DevNull
	})

	s := spec()
	s.JITConfig = executor.Secret(encodedJIT(t, map[string]any{"workFolder": "_work"}))

	if _, err := e.Start(context.Background(), s); err == nil {
		t.Fatal("want an error")
	}

	if len(f.started) != 0 {
		t.Fatal("no container may start")
	}

	if len(f.called("volume rm")) != 1 {
		t.Fatal("the workspace volume must be removed")
	}
}

func TestStartRejections(t *testing.T) {
	t.Parallel()

	t.Run("bad id", func(t *testing.T) {
		t.Parallel()

		s := spec()
		s.InstanceID = "../x"

		if _, err := newExec(goodEngine(), nil).Start(context.Background(), s); err == nil {
			t.Fatal("want error")
		}
	})

	t.Run("bad image", func(t *testing.T) {
		t.Parallel()

		s := spec()
		s.Image = "--privileged"

		if _, err := newExec(goodEngine(), nil).Start(context.Background(), s); err == nil || !strings.Contains(err.Error(), "invalid container image") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("not linux", func(t *testing.T) {
		t.Parallel()

		if _, err := newExec(goodEngine(), func(o *Options) { o.GOOS = "windows" }).Start(context.Background(), spec()); !errors.Is(err, executor.ErrUnavailable) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no engine", func(t *testing.T) {
		t.Parallel()

		e := newExec(goodEngine(), func(o *Options) { o.LookPath = func(string) (string, error) { return "", errors.New("x") } })
		if _, err := e.Start(context.Background(), spec()); !errors.Is(err, executor.ErrUnavailable) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		ctx, cancel := context.WithCancel(context.Background())
		f.on("run", func([]string) ([]byte, error) { cancel(); return nil, nil })

		if _, err := newExec(f, nil).Start(ctx, spec()); err == nil {
			t.Fatal("want error")
		}

		if len(f.called("volume rm")) != 1 {
			t.Fatal("volume must be removed when start is abandoned")
		}
	})

	t.Run("client start fails", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.startErr = errors.New("exec failed")

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err == nil || len(f.called("volume rm")) != 1 {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("volume create fails", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("volume create", fail("denied"))

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err == nil || !strings.Contains(err.Error(), "workspace volume") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("volume init fails", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("run", fail("chmod: not found"))

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err == nil || !strings.Contains(err.Error(), "initialize workspace volume") {
			t.Fatalf("got %v", err)
		}
	})
}

// ---- images ----

func TestArchitectureMismatchIsRefused(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("image inspect", ok("linux/amd64"))

	_, err := newExec(f, nil).Start(context.Background(), spec())
	if err == nil || !strings.Contains(err.Error(), "linux/amd64") || !strings.Contains(err.Error(), "linux/arm64") {
		t.Fatalf("got %v", err)
	}

	if len(f.started) != 0 {
		t.Fatal("must not start a mismatched image")
	}
}

func TestPullPolicies(t *testing.T) {
	t.Parallel()

	t.Run("missing pulls when absent", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		n := 0
		f.on("image inspect", func([]string) ([]byte, error) {
			n++
			if n == 1 {
				return []byte("Error: No such image"), errors.New("exit 1")
			}

			return []byte("linux/arm64"), nil
		})

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err != nil || len(f.called("pull")) != 1 {
			t.Fatalf("%v pulls=%d", err, len(f.called("pull")))
		}
	})

	t.Run("missing does not pull when present", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		if _, err := newExec(f, nil).Start(context.Background(), spec()); err != nil || len(f.called("pull")) != 0 {
			t.Fatalf("%v", err)
		}
	})

	t.Run("always", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		if _, err := newExec(f, func(o *Options) { o.PullPolicy = PullAlways }).Start(context.Background(), spec()); err != nil || len(f.called("pull")) != 1 {
			t.Fatalf("%v", err)
		}

		f2 := goodEngine()
		f2.on("pull", fail("unauthorized"))

		if _, err := newExec(f2, func(o *Options) { o.PullPolicy = PullAlways }).Start(context.Background(), spec()); err == nil || !strings.Contains(err.Error(), "pull image") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("never", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("image inspect", fail("No such image"))

		_, err := newExec(f, func(o *Options) { o.PullPolicy = PullNever }).Start(context.Background(), spec())
		if err == nil || !strings.Contains(err.Error(), "pull_policy") || len(f.called("pull")) != 0 {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("pull failure", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("image inspect", fail("No such image"))
		f.on("pull", fail("manifest unknown"))

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("still unreadable after pull", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("image inspect", fail("boom"))

		if _, err := newExec(f, nil).Start(context.Background(), spec()); err == nil || !strings.Contains(err.Error(), "inspect image") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestDefaultImageUsedWhenSpecHasNone(t *testing.T) {
	f := goodEngine()
	s := spec()
	s.Image = ""

	p, err := newExec(f, nil).Start(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}

	if got := f.started[0].args[len(f.started[0].args)-2]; got != DefaultImage {
		t.Fatalf("image %q", got)
	}

	f.client.finish(nil)
	<-p.Done()
}

// ---- process semantics ----

func startProc(t *testing.T, f *fakeEngine) executor.Process {
	t.Helper()

	p, err := newExec(f, nil).Start(context.Background(), spec())
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func TestExitCodeComesFromContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		inspect string
		client  error
		code    int
		signal  string
		wantErr bool
	}{
		{"success", "exited 0 false", nil, 0, "", false},
		{"job failure", "exited 3 false", exitErr(3), 3, "", false},
		// `docker run` itself exits 125-127 on CLI errors; the container state wins.
		{"cli exit differs from container", "exited 0 false", exitErr(125), 0, "", false},
		{"sigterm", "exited 143 false", exitErr(143), 143, "SIGTERM", false},
		{"oom", "exited 137 true", exitErr(137), 137, "OOM", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := goodEngine()
			f.on("inspect", ok(tt.inspect))

			p := startProc(t, f)
			f.client.finish(tt.client)
			<-p.Done()

			ex := p.Exit()
			if ex.Code != tt.code || ex.Signal != tt.signal || (ex.Err != nil) != tt.wantErr {
				t.Fatalf("%+v", ex)
			}

			// Done means the container is gone: it was force-removed.
			if len(f.called("rm")) == 0 {
				t.Fatal("container not removed before Done")
			}
		})
	}
}

func TestExitFallsBackToClientStatusWhenContainerUnknown(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("inspect", fail("No such object"))

	p := startProc(t, f)
	f.client.finish(exitErr(7))
	<-p.Done()

	if ex := p.Exit(); ex.Code != 7 {
		t.Fatalf("%+v", ex)
	}

	f2 := goodEngine()
	f2.on("inspect", ok("garbage"))

	p2 := startProc(t, f2)
	f2.client.finish(errors.New("pipe broken"))
	<-p2.Done()

	if ex := p2.Exit(); ex.Code != -1 || ex.Err == nil {
		t.Fatalf("%+v", ex)
	}

	f3 := goodEngine()
	f3.on("inspect", ok("exited x false"))

	p3 := startProc(t, f3)
	f3.client.finish(nil)
	<-p3.Done()

	if ex := p3.Exit(); ex.Code != 0 {
		t.Fatalf("%+v", ex)
	}
}

func TestClientDeathWhileContainerRunsKillsContainer(t *testing.T) {
	t.Parallel()

	f := goodEngine()

	var mu sync.Mutex

	killed := false
	f.on("kill", func([]string) ([]byte, error) { mu.Lock(); killed = true; mu.Unlock(); return nil, nil })
	f.on("inspect", func([]string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()

		if killed {
			return []byte("exited 137 false"), nil
		}

		return []byte("running 0 false"), nil
	})

	p := startProc(t, f)
	f.client.finish(errors.New("docker client crashed"))
	<-p.Done()

	mu.Lock()
	defer mu.Unlock()

	if !killed {
		t.Fatal("a container left running by a dead client must be killed")
	}

	if ex := p.Exit(); !ex.Forced {
		t.Fatalf("%+v", ex)
	}
}

func TestStopGracefulUsesDockerStop(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	stopCalled := make(chan []string, 1)
	f.on("stop", func(a []string) ([]byte, error) { stopCalled <- a; return nil, nil })

	p := startProc(t, f)

	// The container honors SIGTERM: stop returns and the client exits with 143.
	go func() {
		a := <-stopCalled
		_ = a

		f.on("inspect", ok("exited 143 false"))
		f.client.finish(exitErr(143))
	}()

	if err := p.Stop(context.Background(), 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	<-p.Done()

	if ex := p.Exit(); ex.Forced || ex.Signal != "SIGTERM" {
		t.Fatalf("graceful stop reported as forced: %+v", ex)
	}

	if len(f.called("kill")) != 0 {
		t.Fatal("kill must not be used when the container stopped gracefully")
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("stop", ok("")) // the engine returns but the container never exits on its own

	killed := make(chan struct{})
	f.on("kill", func([]string) ([]byte, error) {
		close(killed)
		f.on("inspect", ok("exited 137 false"))
		f.client.finish(exitErr(137))

		return nil, nil
	})

	p := startProc(t, f)

	// Grace 0: the stop deadline (grace+5s) would be slow; use a tiny grace and a
	// context so the test stays fast while still exercising the escalation path.
	start := time.Now()
	if err := p.Stop(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	<-killed
	<-p.Done()

	if time.Since(start) > 30*time.Second {
		t.Fatal("escalation too slow")
	}

	if ex := p.Exit(); !ex.Forced || ex.Signal != "SIGKILL" {
		t.Fatalf("%+v", ex)
	}
}

func TestStopContextCancelAndAlreadyDone(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("stop", ok(""))

	p := startProc(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := p.Stop(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}

	f.client.finish(nil)
	<-p.Done()

	if err := p.Stop(context.Background(), time.Second); err != nil {
		t.Fatalf("stopping a finished container must succeed: %v", err)
	}
}

func TestKill(t *testing.T) {
	t.Parallel()

	t.Run("ok", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		p := startProc(t, f)

		if err := p.Kill(); err != nil || len(f.called("kill")) != 1 {
			t.Fatal(err)
		}

		f.client.finish(nil)
		<-p.Done()
	})

	t.Run("already gone is not an error", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("kill", fail("Error: container is not running"))

		p := startProc(t, f)
		if err := p.Kill(); err != nil {
			t.Fatal(err)
		}

		f.client.finish(nil)
		<-p.Done()
	})

	t.Run("engine failure falls back to killing the client", func(t *testing.T) {
		t.Parallel()

		f := goodEngine()
		f.on("kill", fail("daemon unresponsive"))
		f.on("inspect", ok("exited 137 false"))

		p := startProc(t, f)
		if err := p.Kill(); err == nil {
			t.Fatal("want error")
		}

		<-f.client.killed
		<-p.Done()
	})
}

// ---- cleanup ----

func TestCleanupIdempotentAndTolerant(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("rm", fail("Error: No such container: baremetal-r1"))
	f.on("volume rm", fail("Error: No such volume: baremetal-r1"))

	e := newExec(f, nil)

	for range 3 {
		if err := e.Cleanup(context.Background(), "r1"); err != nil {
			t.Fatalf("cleanup of absent resources must succeed: %v", err)
		}
	}

	// Real failures are reported (never silently marked successful).
	f.on("rm", fail("Error: removal of container is already in progress"))

	if err := e.Cleanup(context.Background(), "r1"); err == nil {
		t.Fatal("real cleanup failure must be reported")
	}

	// Invalid ids are ignored, and a missing engine means nothing to clean.
	if err := e.Cleanup(context.Background(), "../x"); err != nil {
		t.Fatal(err)
	}

	none := newExec(f, func(o *Options) { o.LookPath = func(string) (string, error) { return "", errors.New("x") } })
	if err := none.Cleanup(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
}

func TestOrphans(t *testing.T) {
	t.Parallel()

	f := goodEngine()
	f.on("ps", ok("r1\nr2\n../evil\n\n"))

	ids, err := newExec(f, nil).Orphans(context.Background())
	if err != nil || !slices.Equal(ids, []string{"r1", "r2"}) {
		t.Fatalf("%v %v", ids, err)
	}

	f.on("ps", fail("daemon down"))

	if _, err := newExec(f, nil).Orphans(context.Background()); err == nil {
		t.Fatal("want error")
	}

	none := newExec(f, func(o *Options) { o.LookPath = func(string) (string, error) { return "", errors.New("x") } })
	if _, err := none.Orphans(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func TestNameAndDefaults(t *testing.T) {
	t.Parallel()

	e := New(Options{})
	if e.Name() != "container" || e.opts.Runtime != "auto" || e.opts.PullPolicy != PullMissing || e.opts.DefaultImage != DefaultImage || e.opts.PidsLimit != DefaultPidsLimit {
		t.Fatalf("%+v", e.opts)
	}
}

func TestSocketGID(t *testing.T) {
	t.Parallel()

	if _, ok := socketGID("/definitely/not/here"); ok {
		t.Fatal("missing socket must not report a gid")
	}
}
