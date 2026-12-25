package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
)

// cliEnv is an isolated data dir with a valid config and a populated database.
type cliEnv struct {
	dir     string
	cfgPath string
	store   *storage.Store
}

func newCLIEnv(t *testing.T, populate bool) *cliEnv {
	t.Helper()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := "version: 1\ndata_dir: " + dir + "\ngithub:\n  url: https://github.com/o/r\npools:\n" +
		"  - name: baremetal-linux\n    os: linux\n    arch: amd64\n    executor: native\n    runner: {cpu: \"2\", memory: 4GiB, disk: 20GiB}\n"

	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BAREMETAL_CONFIG", cfgPath)

	env := &cliEnv{dir: dir, cfgPath: cfgPath}

	if populate {
		s, err := storage.Open(context.Background(), filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = s.Close() })

		env.store = s
		ctx := context.Background()
		now := time.Now()

		_ = s.PutNode(ctx, storage.Node{ID: "n1", Name: "mini", OS: "darwin", Arch: "arm64", Executors: []string{"native"},
			Capacity: resources.Spec{CPU: 8000, Memory: 12 * resources.GiB, Disk: 100 * resources.GiB}, EnrolledAt: now, LastSeen: now})
		_ = s.PutScaleSet(ctx, storage.ScaleSet{PoolID: "baremetal-linux", ScaleSetID: 42, Name: "baremetal-linux", UpdatedAt: now})
		_ = s.PutRunner(ctx, &runner.Instance{ID: "r1", PoolID: "baremetal-linux", NodeID: "n1", State: runner.Running, CreatedAt: now, UpdatedAt: now, StateSince: now})
		_ = s.PutRunner(ctx, &runner.Instance{ID: "r2", PoolID: "baremetal-linux", NodeID: "n1", State: runner.CleanupFailed, Cleanup: runner.CleanupError, Error: "device busy", CreatedAt: now, UpdatedAt: now, StateSince: now})
		_ = s.PutRunner(ctx, &runner.Instance{ID: "r3", PoolID: "baremetal-linux", NodeID: "n1", State: runner.Finished, Exec: runner.ExecCompleted, Cleanup: runner.CleanupOK, CreatedAt: now, UpdatedAt: now, StateSince: now})
		_ = s.StartAttempt(ctx, storage.Attempt{ID: "a1", RunnerID: "r9", PoolID: "baremetal-linux", NodeID: "n1", StartedAt: now})
		_ = s.FinishAttempt(ctx, "a1", now, false, "disk full")

		st := controller.Status{
			Version: "v9", StartedAt: now, UpdatedAt: now, GitHubURL: "https://github.com/o/r",
			Pools: []controller.PoolStatus{{Name: "baremetal-linux", ScaleSetID: 42, RunsOn: "baremetal-linux", GitHubConnected: true, AssignedJobs: 2, Desired: 2, Running: 1, Capacity: 3}},
			Nodes: []controller.NodeStatus{{ID: "n1", Name: "mini", OS: "darwin", Arch: "arm64", Connected: true, Runners: 2, MaxRunners: 2}},
		}

		raw, _ := json.Marshal(st)
		_ = s.SetMeta(ctx, controller.StatusMetaKey, string(raw))
	}

	return env
}

func runCLI(t *testing.T, args ...string) (stdout string, err error) {
	t.Helper()

	root := newRootCmd()

	var out, errb bytes.Buffer

	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(args)

	err = root.ExecuteContext(context.Background())

	return out.String(), err
}

func exitCodeOf(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}

	if err != nil {
		return exitFailure
	}

	return exitOK
}

func TestVersion(t *testing.T) {
	out, err := runCLI(t, "version")
	if err != nil || !strings.Contains(out, "baremetal") || !strings.Contains(out, "scaleset") {
		t.Fatalf("%q %v", out, err)
	}

	out, err = runCLI(t, "version", "--json")
	if err != nil {
		t.Fatal(err)
	}

	var m map[string]string
	if err := json.Unmarshal([]byte(out), &m); err != nil || m["version"] == "" || m["os"] == "" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestConfigValidateExitCodes(t *testing.T) {
	env := newCLIEnv(t, false)

	if out, err := runCLI(t, "config", "validate"); err != nil || !strings.Contains(out, "valid") {
		t.Fatalf("%q %v", out, err)
	}

	if err := os.WriteFile(env.cfgPath, []byte("version: 1\nbogus: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLI(t, "config", "validate"); exitCodeOf(err) != exitConfig {
		t.Fatalf("unknown keys must exit %d, got %v", exitConfig, err)
	}

	// Parses but is invalid.
	if err := os.WriteFile(env.cfgPath, []byte("version: 1\nmode: nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runCLI(t, "config", "validate", "--json")
	if exitCodeOf(err) != exitConfig || !strings.Contains(out, `"valid": false`) {
		t.Fatalf("%q %v", out, err)
	}

	if err := os.Remove(env.cfgPath); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLI(t, "config", "validate"); exitCodeOf(err) != exitConfig || !strings.Contains(err.Error(), "baremetal init") {
		t.Fatalf("missing config must point to init: %v", err)
	}
}

func TestStatusHumanAndJSON(t *testing.T) {
	newCLIEnv(t, true)

	out, err := runCLI(t, "status")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"running", "baremetal-linux", "connected", "mini", "disk full", "device busy", "Active runners: 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "\x1b[") {
		t.Error("output must not contain ANSI escapes")
	}

	// A pool shows what its nodes accept (CAPACITY); each node shows how many
	// runners it accepts at once (MAX).
	if !strings.Contains(out, "CAPACITY") || !regexp.MustCompile(`baremetal-linux\s.*\s1\s+3\n`).MatchString(out) {
		t.Errorf("pool capacity missing:\n%s", out)
	}

	if !regexp.MustCompile(`mini\s+darwin/arm64\s+connected\s+2\s+2\s`).MatchString(out) {
		t.Errorf("node max runners missing:\n%s", out)
	}

	out, err = runCLI(t, "status", "--json")
	if err != nil {
		t.Fatal(err)
	}

	var rep struct {
		Alive         bool                  `json:"controller_running"`
		ActiveRunners []struct{ ID string } `json:"active_runners"`
		CleanupErrors []struct{ ID string } `json:"cleanup_errors"`
	}

	if err := json.Unmarshal([]byte(out), &rep); err != nil || !rep.Alive || len(rep.ActiveRunners) != 2 || len(rep.CleanupErrors) != 1 {
		t.Fatalf("%v %+v", err, rep)
	}
}

func TestStatusWithoutControllerExitsNotReady(t *testing.T) {
	newCLIEnv(t, false)

	_, err := runCLI(t, "status")
	if exitCodeOf(err) != exitNotReady {
		t.Fatalf("want exit %d, got %v", exitNotReady, err)
	}
}

func TestStatusStaleController(t *testing.T) {
	env := newCLIEnv(t, true)

	st := controller.Status{Version: "v1", UpdatedAt: time.Now().Add(-time.Hour), GitHubURL: "https://github.com/o/r"}
	raw, _ := json.Marshal(st)
	_ = env.store.SetMeta(context.Background(), controller.StatusMetaKey, string(raw))

	out, err := runCLI(t, "status")
	if err != nil || !strings.Contains(out, "NOT RUNNING") {
		t.Fatalf("stale status must be reported as not running:\n%s %v", out, err)
	}
}

func TestListings(t *testing.T) {
	newCLIEnv(t, true)

	out, err := runCLI(t, "runners", "list")
	if err != nil || !strings.Contains(out, "r1") || !strings.Contains(out, "r2") || strings.Contains(out, "r3") {
		t.Fatalf("active listing must hide finished runners:\n%s %v", out, err)
	}

	out, _ = runCLI(t, "runners", "list", "--all")
	if !strings.Contains(out, "r3") {
		t.Fatalf("--all must include finished runners:\n%s", out)
	}

	out, err = runCLI(t, "runners", "list", "--json")
	if err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("%q %v", out, err)
	}

	out, err = runCLI(t, "nodes", "list")
	if err != nil || !strings.Contains(out, "mini") || !strings.Contains(out, "darwin/arm64") {
		t.Fatalf("%q %v", out, err)
	}

	out, err = runCLI(t, "pools", "list")
	if err != nil || !strings.Contains(out, "baremetal-linux") || !strings.Contains(out, "42") {
		t.Fatalf("pool listing must show the scale set id and runs-on label:\n%s %v", out, err)
	}

	out, err = runCLI(t, "pools", "list", "--json")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, `"runs_on": "baremetal-linux"`) {
		t.Fatalf("%q %v", out, err)
	}
}

func TestNodesDrain(t *testing.T) {
	env := newCLIEnv(t, true)

	out, err := runCLI(t, "nodes", "drain", "mini")
	if err != nil || !strings.Contains(out, "draining") {
		t.Fatalf("%q %v", out, err)
	}

	n, _ := env.store.GetNode(context.Background(), "n1")
	if !n.Draining {
		t.Fatal("flag not stored")
	}

	if _, err := runCLI(t, "nodes", "drain", "mini", "--undo"); err != nil {
		t.Fatal(err)
	}

	if n, _ = env.store.GetNode(context.Background(), "n1"); n.Draining {
		t.Fatal("--undo must clear the flag")
	}

	if _, err := runCLI(t, "nodes", "drain", "ghost"); err == nil {
		t.Fatal("unknown node must fail")
	}
}

func TestLogs(t *testing.T) {
	env := newCLIEnv(t, true)

	logDir := filepath.Join(env.dir, "logs")
	_ = os.MkdirAll(logDir, 0o700)
	_ = os.WriteFile(filepath.Join(logDir, "baremetal.log"), []byte("l1\nl2\nl3\n"), 0o600)

	out, err := runCLI(t, "logs", "-n", "2")
	if err != nil || out != "l2\nl3\n" {
		t.Fatalf("%q %v", out, err)
	}

	diag := app.DiagDir(&config.Config{DataDir: env.dir})
	_ = os.MkdirAll(diag, 0o700)
	_ = os.WriteFile(filepath.Join(diag, "r1.log"), []byte("exit_code: 0\n"), 0o600)

	if out, err = runCLI(t, "logs", "r1"); err != nil || !strings.Contains(out, "exit_code: 0") {
		t.Fatalf("%q %v", out, err)
	}

	if _, err := runCLI(t, "logs", "../../etc/passwd"); exitCodeOf(err) != exitConfig {
		t.Fatalf("path traversal in runner id must be rejected: %v", err)
	}

	if _, err := runCLI(t, "logs", "missing"); exitCodeOf(err) != exitNotReady {
		t.Fatalf("missing diagnostics: %v", err)
	}
}

func TestHumanAge(t *testing.T) {
	t.Parallel()

	for in, want := range map[time.Duration]string{5 * time.Second: "5s", 3 * time.Minute: "3m", 90 * time.Minute: "1h30m", 72 * time.Hour: "3d"} {
		if got := humanAge(time.Now().Add(-in)); got != want {
			t.Errorf("humanAge(%v)=%q want %q", in, got, want)
		}
	}

	if humanAge(time.Time{}) != "-" {
		t.Error("zero time")
	}
}

func TestStatusShowsReadableSizes(t *testing.T) {
	env := newCLIEnv(t, true)

	st := controller.Status{Version: "v1", UpdatedAt: time.Now(), GitHubURL: "https://github.com/o/r", Nodes: []controller.NodeStatus{{
		ID: "n1", Name: "node-a", OS: "linux", Arch: "amd64", Connected: true,
		Capacity: resources.Spec{CPU: resources.Cores(3), Memory: 29594632 * resources.KiB, Disk: 12473712 * resources.KiB},
		Reserved: resources.Spec{CPU: resources.Cores(1), Memory: 6 * resources.GiB, Disk: 4 * resources.GiB},
	}}}
	raw, _ := json.Marshal(st)
	_ = env.store.SetMeta(context.Background(), controller.StatusMetaKey, string(raw))

	out, err := runCLI(t, "status")
	if err != nil || !strings.Contains(out, "6GiB/28.2GiB") || !strings.Contains(out, "4GiB/11.9GiB") || strings.Contains(out, "KiB") {
		t.Fatalf("sizes must be readable:\n%s %v", out, err)
	}

	// JSON keeps exact values.
	out, err = runCLI(t, "status", "--json")
	if err != nil || !strings.Contains(out, "29594632KiB") {
		t.Fatalf("JSON must stay exact:\n%s %v", out, err)
	}
}

func TestConfigSetsDataDir(t *testing.T) {
	dir := t.TempDir()

	explicit := filepath.Join(dir, "a.yaml")
	_ = os.WriteFile(explicit, []byte("mode: agent\ndata_dir: /srv/bm\n"), 0o600)

	implicit := filepath.Join(dir, "b.yaml")
	_ = os.WriteFile(implicit, []byte("mode: agent\n"), 0o600)

	if !configSetsDataDir(explicit) || configSetsDataDir(implicit) || configSetsDataDir(filepath.Join(dir, "missing.yaml")) {
		t.Fatal("data_dir detection is wrong")
	}
}

func TestLaunchdInstallHint(t *testing.T) {
	t.Parallel()

	if got := launchdInstallHint(true, ""); got != "baremetal service install" {
		t.Fatal(got)
	}

	if got := launchdInstallHint(false, "ci"); !strings.Contains(got, "sudo baremetal service install --daemon --run-as ci --config") {
		t.Fatal(got)
	}
}
