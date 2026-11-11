//go:build realgithub

// Package realgithub is the OPT-IN end-to-end suite that drives a real GitHub
// repository. It is never run by `go test ./...` (build tag) and refuses to run
// without BAREMETAL_E2E_REPO and BAREMETAL_E2E_TOKEN. It pushes workflow files to,
// dispatches workflows in, and creates runner scale sets for that repository:
// use a DEDICATED, PRIVATE test repository, never a production one.
//
// See docs/testing.md for the procedure, token permissions and scenarios.
package realgithub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// target is the real repository under test.
type target struct {
	owner, repo, token string
	hc                 *http.Client
}

func requireTarget(t *testing.T) *target {
	t.Helper()

	slug, token := os.Getenv("BAREMETAL_E2E_REPO"), os.Getenv("BAREMETAL_E2E_TOKEN")
	if slug == "" || token == "" {
		t.Skip("real GitHub E2E is opt-in: set BAREMETAL_E2E_REPO=owner/repo (a dedicated PRIVATE test repository) and BAREMETAL_E2E_TOKEN; see docs/testing.md")
	}

	owner, repo, ok := strings.Cut(slug, "/")
	if !ok || owner == "" || repo == "" {
		t.Fatalf("BAREMETAL_E2E_REPO must look like owner/repo, got %q", slug)
	}

	tg := &target{owner: owner, repo: repo, token: token, hc: &http.Client{Timeout: 30 * time.Second}}

	// Safety: refuse public repositories. Destructive tests must never run
	// against something world-visible (native runners + public PRs = RCE).
	var info struct {
		Private bool `json:"private"`
	}

	if code, err := tg.api(context.Background(), http.MethodGet, "", nil, &info); err != nil || code != http.StatusOK {
		t.Fatalf("cannot read %s: status %d err %v", slug, code, err)
	}

	if !info.Private && os.Getenv("BAREMETAL_E2E_ALLOW_PUBLIC") != "I-UNDERSTAND-THE-RISK" {
		t.Fatalf("%s is PUBLIC: refusing to run (use a private test repository)", slug)
	}

	return tg
}

// api calls the GitHub REST API for this repository ("" = the repo itself).
func (tg *target) api(ctx context.Context, method, path string, body, out any) (int, error) {
	var rd io.Reader

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}

		rd = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("https://api.github.com/repos/%s/%s%s", tg.owner, tg.repo, path), rd)
	if err != nil {
		return 0, err
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+tg.token)

	resp, err := tg.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if out != nil && len(data) > 0 && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}

	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, truncate(string(data), 300))
	}

	return resp.StatusCode, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}

	return s
}

func randID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}

// ---- workflows ----

type workflow struct {
	file string // file name under .github/workflows
	name string
}

// pushWorkflow creates (or replaces) a workflow file on the default branch and
// registers cleanup that deletes it.
func (tg *target) pushWorkflow(t *testing.T, name, content string) workflow {
	t.Helper()

	file := name + ".yml"
	path := "/contents/.github/workflows/" + file
	ctx := context.Background()

	var existing struct {
		SHA string `json:"sha"`
	}

	_, _ = tg.api(ctx, http.MethodGet, path, nil, &existing)

	body := map[string]any{"message": "test(e2e): " + name, "content": base64.StdEncoding.EncodeToString([]byte(content))}
	if existing.SHA != "" {
		body["sha"] = existing.SHA
	}

	if _, err := tg.api(ctx, http.MethodPut, path, body, nil); err != nil {
		t.Fatalf("push workflow (token needs Contents: write and Workflows: write / classic `workflow` scope): %v", err)
	}

	t.Cleanup(func() {
		var cur struct {
			SHA string `json:"sha"`
		}

		if _, err := tg.api(context.Background(), http.MethodGet, path, nil, &cur); err == nil {
			_, _ = tg.api(context.Background(), http.MethodDelete, path, map[string]any{"message": "test(e2e): cleanup " + name, "sha": cur.SHA}, nil)
		}
	})

	return workflow{file: file, name: name}
}

type run struct {
	ID         int64  `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	CreatedAt  string `json:"created_at"`
}

// dispatch starts the workflow and returns the new run.
func (tg *target) dispatch(t *testing.T, wf workflow) run {
	t.Helper()

	ctx := context.Background()
	before := time.Now().Add(-5 * time.Second)

	// GitHub needs a moment before a freshly pushed workflow can be dispatched.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		_, err := tg.api(ctx, http.MethodPost, "/actions/workflows/"+wf.file+"/dispatches", map[string]any{"ref": tg.defaultBranch(t)}, nil)
		if err == nil {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("dispatch %s: %v", wf.file, err)
		}

		time.Sleep(3 * time.Second)
	}

	for time.Now().Before(deadline.Add(2 * time.Minute)) {
		var out struct {
			Runs []run `json:"workflow_runs"`
		}

		if _, err := tg.api(ctx, http.MethodGet, "/actions/workflows/"+wf.file+"/runs?event=workflow_dispatch&per_page=5", nil, &out); err == nil {
			for _, r := range out.Runs {
				if ts, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil && ts.After(before) {
					return r
				}
			}
		}

		time.Sleep(2 * time.Second)
	}

	t.Fatalf("no run appeared for %s", wf.file)

	return run{}
}

func (tg *target) defaultBranch(t *testing.T) string {
	t.Helper()

	var info struct {
		DefaultBranch string `json:"default_branch"`
	}

	if _, err := tg.api(context.Background(), http.MethodGet, "", nil, &info); err != nil {
		t.Fatal(err)
	}

	return info.DefaultBranch
}

type job struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	RunnerName  string `json:"runner_name"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
}

func (tg *target) jobs(t *testing.T, runID int64) []job {
	t.Helper()

	var out struct {
		Jobs []job `json:"jobs"`
	}

	if _, err := tg.api(context.Background(), http.MethodGet, fmt.Sprintf("/actions/runs/%d/jobs", runID), nil, &out); err != nil {
		t.Fatal(err)
	}

	return out.Jobs
}

func (tg *target) getRun(t *testing.T, id int64) run {
	t.Helper()

	var r run
	if _, err := tg.api(context.Background(), http.MethodGet, fmt.Sprintf("/actions/runs/%d", id), nil, &r); err != nil {
		t.Fatal(err)
	}

	return r
}

// waitRun waits for the run to complete and returns it.
func (tg *target) waitRun(t *testing.T, id int64, timeout time.Duration) run {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if r := tg.getRun(t, id); r.Status == "completed" {
			return r
		}

		time.Sleep(5 * time.Second)
	}

	t.Fatalf("run %d did not complete within %s", id, timeout)

	return run{}
}

// registeredRunners lists self-hosted runner names matching prefix.
func (tg *target) registeredRunners(t *testing.T, prefix string) []string {
	t.Helper()

	var out struct {
		Runners []struct {
			Name string `json:"name"`
		} `json:"runners"`
	}

	if _, err := tg.api(context.Background(), http.MethodGet, "/actions/runners?per_page=100", nil, &out); err != nil {
		t.Fatalf("list runners (token needs Administration: read): %v", err)
	}

	var names []string

	for _, r := range out.Runners {
		if strings.HasPrefix(r.Name, prefix) {
			names = append(names, r.Name)
		}
	}

	return names
}

// ---- the baremetal process under test ----

type instance struct {
	t       *testing.T
	bin     string
	cfgPath string
	dataDir string
	env     []string
	pool    string
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	done    chan struct{}
}

// buildBinary compiles baremetal once per test (or uses BAREMETAL_E2E_BINARY).
func buildBinary(t *testing.T) string {
	t.Helper()

	if p := os.Getenv("BAREMETAL_E2E_BINARY"); p != "" {
		return p
	}

	name := "baremetal"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	out := filepath.Join(t.TempDir(), name)

	cmd := exec.Command("go", "build", "-o", out, "../../cmd/baremetal") //nolint:gosec // fixed arguments
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build baremetal: %v\n%s", err, b)
	}

	return out
}

type poolSpec struct {
	name      string
	cpu       string
	memory    string
	disk      string
	maxRunner int
}

// startInstance writes a standalone configuration for pool and runs
// `baremetal run` as a subprocess until the test ends.
func (tg *target) startInstance(t *testing.T, p poolSpec) *instance {
	t.Helper()

	in := &instance{t: t, bin: buildBinary(t), dataDir: t.TempDir(), pool: p.name, done: make(chan struct{})}
	in.cfgPath = filepath.Join(in.dataDir, "config.yaml")

	cfg := fmt.Sprintf(`version: 1
mode: standalone
data_dir: %q
github:
  url: https://github.com/%s/%s
  auth:
    type: pat
    token_env: BAREMETAL_GITHUB_TOKEN
pools:
  - name: %s
    executor: native
    runner: { cpu: %q, memory: %s, disk: %s }
    max_runners: %d
runner:
  idle_grace: 10s
log:
  level: debug
`, in.dataDir, tg.owner, tg.repo, p.name, p.cpu, p.memory, p.disk, p.maxRunner)

	if err := os.WriteFile(in.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	in.env = append(os.Environ(), "BAREMETAL_GITHUB_TOKEN="+tg.token, "BAREMETAL_DATA_DIR="+in.dataDir)

	if out, err := in.cli("config", "validate"); err != nil {
		t.Fatalf("generated configuration is invalid: %v\n%s", err, out)
	}

	in.start()

	t.Cleanup(func() {
		in.stop()
		tg.deleteScaleSet(t, p.name)
	})

	return in
}

func (in *instance) cli(args ...string) (string, error) {
	cmd := exec.Command(in.bin, append([]string{"--config", in.cfgPath}, args...)...) //nolint:gosec // test binary
	cmd.Env = in.env
	out, err := cmd.CombinedOutput()

	return string(out), err
}

func (in *instance) start() {
	ctx, cancel := context.WithCancel(context.Background())
	in.cancel = cancel

	in.cmd = exec.CommandContext(ctx, in.bin, "--config", in.cfgPath, "run", "--log-file=false") //nolint:gosec // test binary
	in.cmd.Env = in.env
	in.cmd.Stdout, in.cmd.Stderr = &logWriter{t: in.t}, &logWriter{t: in.t}
	in.cmd.Cancel = func() error { return signalTerminate(in.cmd) }
	in.cmd.WaitDelay = 2 * time.Minute

	if err := in.cmd.Start(); err != nil {
		in.t.Fatalf("start baremetal: %v", err)
	}

	go func() { _ = in.cmd.Wait(); close(in.done) }()
}

func (in *instance) stop() {
	if in.cancel == nil {
		return
	}

	in.cancel()
	<-in.done
	in.cancel = nil
	in.done = make(chan struct{})
}

type logWriter struct{ t *testing.T }

func (w *logWriter) Write(p []byte) (int, error) {
	// Output is already redacted by baremetal; still never print the token env.
	w.t.Log(strings.TrimRight(string(p), "\n"))

	return len(p), nil
}

type statusJSON struct {
	Alive  bool `json:"controller_running"`
	Status *struct {
		Pools []struct {
			Name            string `json:"name"`
			GitHubConnected bool   `json:"github_connected"`
			AssignedJobs    int    `json:"assigned_jobs"`
			Starting        int    `json:"starting"`
			Idle            int    `json:"idle"`
			Running         int    `json:"running"`
			Stopping        int    `json:"stopping"`
		} `json:"pools"`
	} `json:"status"`
	ActiveRunners []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"active_runners"`
}

func (in *instance) status() (statusJSON, error) {
	out, err := in.cli("status", "--json")

	var st statusJSON
	if err != nil {
		return st, fmt.Errorf("status: %w: %s", err, out)
	}

	err = json.Unmarshal([]byte(out), &st)

	return st, err
}

// waitConnected waits until the controller runs and GitHub is connected.
func (in *instance) waitConnected(t *testing.T) {
	t.Helper()
	eventually(t, 3*time.Minute, "controller running and connected to GitHub", func() bool {
		st, err := in.status()
		if err != nil || !st.Alive || st.Status == nil {
			return false
		}

		for _, p := range st.Status.Pools {
			if p.Name == in.pool && p.GitHubConnected {
				return true
			}
		}

		return false
	})
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(2 * time.Second)
	}

	t.Fatalf("timed out after %s waiting for: %s", timeout, what)
}

func uniquePool(prefix string) string { return prefix + "-" + randID() }
